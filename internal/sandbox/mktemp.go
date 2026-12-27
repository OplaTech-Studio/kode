package sandbox

import (
	"errors"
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
flags= prefix=tmp given= dir=$TMPDIR
while getopts dqut:p: o; do
  case $o in
  t) prefix=$OPTARG ;;
  p) dir=$OPTARG ;;
  '?') given=y ;;
  *) flags="$flags -$o" ;;
  esac
done
[ "$OPTIND" -gt $# ] && [ -z "$given" ] && exec /usr/bin/mktemp $flags "${dir%/}/$prefix.XXXXXXXXXX"
exec /usr/bin/mktemp "$@"
`

// withMktemp puts mktempScript in front of the PATH of env. It is kept beside the
// temporary directory of the project, where no command can change it, and dir is
// where, for a policy to let commands read it.
func withMktemp(env []string, projectTmpDir string) (with []string, dir string, err error) {
	dir = filepath.Join(filepath.Dir(projectTmpDir), "bin")
	if err := writeMktemp(dir); err != nil {
		return nil, "", fmt.Errorf("prepare mktemp for the sandbox: %w", err)
	}
	with = slices.Clone(env)
	for i, kv := range with {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			with[i] = "PATH=" + dir + string(filepath.ListSeparator) + path
		}
	}
	return with, dir, nil
}

func writeMktemp(dir string) error {
	file := filepath.Join(dir, "mktemp")
	if have, err := os.ReadFile(file); err == nil && string(have) == mktempScript {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	next, err := os.CreateTemp(dir, "mktemp.*") // others may be starting a command too
	if err != nil {
		return err
	}
	_, err = next.WriteString(mktempScript)
	if err = errors.Join(err, next.Chmod(0o700), next.Close()); err == nil {
		err = os.Rename(next.Name(), file)
	}
	if err != nil {
		_ = os.Remove(next.Name())
	}
	return err
}
