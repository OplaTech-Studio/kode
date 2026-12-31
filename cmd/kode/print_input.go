package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// stdinMarker as the last word of a -p command waits for standard input
	// to end; as the only word it makes that input the prompt.
	stdinMarker = "-"
	// maxPipedBytes caps standard input, at what one message may attach from
	// @-mentions.
	maxPipedBytes = 256 << 10
	// pipedInputWait is how long -p waits for the first byte of a pipe nobody
	// said is meant for it: a program that starts kode may leave one open.
	pipedInputWait = 3 * time.Second
)

var (
	errNoPipedInput = errors.New("nothing arrived on standard input")
	// colorCodes are the sequences compilers and test runners print. Any other
	// control character stays, to be shown as an escape: a diff must not be
	// able to hide a line from the model.
	colorCodes = regexp.MustCompile(`\x1b\[[0-9;:]*[mK]`)
)

// printInput is the message a -p run sends.
type printInput struct {
	prompt string
	// piped is what standard input held, attached to the prompt as data.
	piped  string
	images []llm.Image
	schema *answerSchema
}

// printPromptArg joins the -p value and the words after it into the prompt,
// and reports whether they end with stdinMarker.
func printPromptArg(value string, rest []string) (prompt string, readStdin bool) {
	words := slices.Concat([]string{value}, rest)
	if last := len(words) - 1; words[last] == stdinMarker {
		readStdin, words = true, words[:last]
	}
	return cmp.Or(strings.Join(words, " "), stdinMarker), readStdin
}

// readPrintInput reads what the -p run of opts sends besides the command line.
func readPrintInput(ctx context.Context, opts cliOptions, stdin io.Reader, status *ui.Renderer, userHome string) (printInput, error) {
	in := printInput{prompt: opts.PrintPrompt, schema: opts.AnswerSchema}
	for _, path := range opts.Images {
		img, ok := readImageFile(path, userHome)
		if !ok {
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				return in, fmt.Errorf("--image %s: no such file", path)
			}
			return in, fmt.Errorf("--image %s: want a PNG, JPEG, GIF or WebP file of at most %d MiB", path, llm.MaxImageBytes>>20)
		}
		in.images = append(in.images, img)
	}
	if !opts.ReadStdin && !carriesInput(stdin) {
		return in, nil
	}
	wait := pipedInputWait
	if opts.ReadStdin {
		wait = 0
	}
	text, err := readPipedInput(ctx, stdin, wait)
	if errors.Is(err, errNoPipedInput) {
		status.Warn(fmt.Sprintf("%v within %s; going on without it (end the command with - to wait for slow input, or add < /dev/null)", err, wait))
		return in, nil
	}
	if err != nil {
		return in, err
	}
	if opts.ReadStdin && in.prompt == stdinMarker {
		if strings.TrimSpace(text) == "" {
			return in, errors.New("-p - reads the prompt from standard input, which is empty")
		}
		in.prompt = text
		return in, nil
	}
	in.piped = text
	return in, nil
}

// carriesInput reports whether stdin is a pipe, a socket or a file, which is
// where a shell or a parent process puts input; a terminal and /dev/null are
// neither.
func carriesInput(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && (info.Mode().IsRegular() || info.Mode()&(fs.ModeNamedPipe|fs.ModeSocket) != 0)
}

// readPipedInput reads r to its end as text. With a positive wait it gives up
// with errNoPipedInput when not even the first byte comes in that time.
func readPipedInput(ctx context.Context, r io.Reader, wait time.Duration) (string, error) {
	type result struct {
		data []byte
		err  error
	}
	started, done := make(chan struct{}), make(chan result, 1)
	// A read from a pipe cannot be interrupted: after a timeout or Ctrl+C the
	// goroutine stays in it until the process ends.
	go func() {
		defer crash.Recover()
		br := bufio.NewReader(io.LimitReader(r, maxPipedBytes+1))
		_, _ = br.Peek(1)
		close(started)
		data, err := io.ReadAll(br)
		done <- result{data, err}
	}()
	var timeout <-chan time.Time
	if wait > 0 {
		timeout = time.After(wait)
	}
	select {
	case <-started:
	case <-timeout:
		return "", errNoPipedInput
	case <-ctx.Done():
		return "", ctx.Err()
	}
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	switch {
	case res.err != nil:
		return "", fmt.Errorf("read standard input: %w", res.err)
	case len(res.data) > maxPipedBytes:
		return "", fmt.Errorf("standard input holds more than %d KiB; save it to a file and name the file in the prompt, so the model reads the parts it needs", maxPipedBytes>>10)
	case bytes.IndexByte(res.data, 0) >= 0:
		return "", errors.New("standard input is not text")
	}
	return colorCodes.ReplaceAllString(strings.ToValidUTF8(string(res.data), "\uFFFD"), ""), nil
}

// expand resolves the prompt's slash command and @-mentions, adds what the
// model must know about the images and the schema, and attaches the piped
// input, in which commands and mentions have no meaning.
func (in printInput) expand(ctx context.Context, instance *app, status *ui.Renderer, activity *ui.Activity) (string, error) {
	prompt, err := expandOneShotPrompt(ctx, instance, status, activity, in.prompt)
	if err != nil {
		return "", err
	}
	for i := range in.images {
		prompt += fmt.Sprintf("\n[Image #%d]", i+1)
	}
	if in.schema != nil {
		prompt += in.schema.instruction()
	}
	if strings.TrimSpace(in.piped) != "" {
		prompt += tools.PipedInputBlock(in.piped)
	}
	return prompt, nil
}
