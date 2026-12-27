package sandbox

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// mktempScript stands in for the mktemp of macOS, which puts its files into the
// temporary directory of the user whatever TMPDIR says, where the sandbox lets
// nobody write. It names a template in TMPDIR when the call names none.
const mktempScript = `#!/bin/sh
flags= prefix=tmp given=
while getopts dqut: o; do
  case $o in
  t) prefix=$OPTARG ;;
  '?') given=y ;;
  *) flags="$flags -$o" ;;
  esac
done
[ "$OPTIND" -gt $# ] && [ -z "$given" ] && exec /usr/bin/mktemp $flags "${TMPDIR%/}/$prefix.XXXXXXXXXX"
exec /usr/bin/mktemp "$@"
`

// withMktemp puts mktempScript in front of the PATH of env. It is kept beside the
// temporary directory of the project, where no command can change it, and dir is
// where, for a policy to let commands read it.
func withMktemp(env []string, projectTmpDir string) (with []string, dir string, err error) {
	dir = filepath.Join(filepath.Dir(projectTmpDir), "bin")
	file := filepath.Join(dir, "mktemp")
	if have, err := os.ReadFile(file); err != nil || !bytes.Equal(have, []byte(mktempScript)) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, "", fmt.Errorf("prepare mktemp for the sandbox: %w", err)
		}
		next := fmt.Sprintf("%s.%d", file, os.Getpid()) // others may be starting a command too
		if err := os.WriteFile(next, []byte(mktempScript), 0o700); err != nil {
			return nil, "", fmt.Errorf("prepare mktemp for the sandbox: %w", err)
		}
		if err := os.Rename(next, file); err != nil {
			return nil, "", fmt.Errorf("prepare mktemp for the sandbox: %w", err)
		}
	}
	with = slices.Clone(env)
	for i, kv := range with {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			with[i] = "PATH=" + dir + string(filepath.ListSeparator) + path
		}
	}
	return with, dir, nil
}
