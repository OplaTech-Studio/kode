package ui

import "context"

// ExternalReadPrompt describes a request to read a directory outside the active worktree.
type ExternalReadPrompt struct {
	AgentName  string
	TargetPath string
	Directory  string
	// Secret says that the file is in the worktree, which holds the home of the user, and
	// lies where that keeps credentials or private data.
	Secret bool
}

// ReadScope is the user's answer to an external read prompt.
type ReadScope uint8

const (
	ReadDenied    ReadScope = iota
	ReadFileOnly            // this one file, this one time
	ReadDirectory           // the whole directory, read-only, for the session
)

// ApproveExternalRead asks whether a file outside the workspace may be read:
// once, or with its directory readable for the session, or not at all.
func (p *Prompter) ApproveExternalRead(ctx context.Context, req ExternalReadPrompt) (ReadScope, error) {
	if !CanAsk(ctx, p) {
		return ReadDenied, nil
	}
	res, err := p.settled(ctx, req.Request(), func(left ApprovalResult) (ApprovalResult, error) { return p.askRead(ctx, req, left) })
	switch {
	case err != nil:
		return ReadDenied, err
	case !res.Approved && res.Feedback != "":
		return ReadDenied, ReadRefusal(res.Feedback)
	case !res.Approved:
		return ReadDenied, nil
	case res.Choice == ChoicePersist:
		return ReadDirectory, nil
	}
	return ReadFileOnly, nil
}

func (p *Prompter) askRead(ctx context.Context, req ExternalReadPrompt, left ApprovalResult) (ApprovalResult, error) {
	defer p.begin(req.AgentName)()
	what, options := "Read credentials or private data of yours", []dialogOption{{label: "Yes, this file once", choice: ChoiceYes}}
	if !req.Secret {
		what, options = "Read outside the workspace", appendGrant(options, "Yes, and allow reading "+req.Directory+" for this session")
	}
	return p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, what),
		body:     indented(func(w int) []string { return textRows(w, req.TargetPath) }),
		notes:    askingBecause("", left),
		later:    left.Later,
		question: "Do you want to allow this read?",
		options:  append(options, dialogOption{label: "No", choice: ChoiceNo}),
	})
}
