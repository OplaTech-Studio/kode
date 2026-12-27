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

// timeoutScript is the timeout of GNU, which macOS does not have and models use.
const timeoutScript = `#!/usr/bin/perl
use strict; use Time::HiRes qw(alarm);
my ($kill, $sig) = (0, 'TERM');
sub secs { (shift // '') =~ /^(\d*\.?\d+)([smhd]?)$/ or do { print STDERR "timeout: bad duration\n"; exit 125 }; $1 * {'' => 1, s => 1, m => 60, h => 3600, d => 86400}->{$2} }
while (@ARGV && $ARGV[0] =~ /^-/) {
  my $o = shift;
  last if $o eq '--';
  if ($o =~ /^(?:-k|--kill-after=?)(.*)/) { $kill = secs(length $1 ? $1 : shift) }
  elsif ($o =~ /^(?:-s|--signal=?)(.*)/) { ($sig = length $1 ? $1 : shift) =~ s/^SIG// }
}
my $limit = secs(shift);
my $pid = fork // die "timeout: $!\n";
if (!$pid) { exec { $ARGV[0] } @ARGV or do { print STDERR "timeout: $ARGV[0]: $!\n"; exit 127 } }
my $late = 0;
$SIG{ALRM} = sub { kill($late++ ? 'KILL' : $sig, $pid); alarm $kill if $late == 1 && $kill };
alarm $limit if $limit;
1 while waitpid($pid, 0) < 0 && $!{EINTR};
exit($late ? 124 : $? & 127 ? 128 + ($? & 127) : $? >> 8);
`

// withMktemp puts the scripts in front of the PATH of env, that for timeout where
// there is none. They are kept beside the temporary directory of the project, where
// no command can change them, and dir is where, for a policy to let commands read it.
func withMktemp(env []string, projectTmpDir string) (with []string, dir string, err error) {
	dir = filepath.Join(filepath.Dir(projectTmpDir), "bin")
	with = slices.Clone(env)
	for i, kv := range with {
		path, ok := strings.CutPrefix(kv, "PATH=")
		if !ok {
			continue
		}
		with[i] = "PATH=" + dir + string(filepath.ListSeparator) + path
		if !slices.ContainsFunc(filepath.SplitList(path), func(d string) bool { _, err := os.Stat(filepath.Join(d, "timeout")); return err == nil }) {
			err = writeScript(dir, "timeout", timeoutScript)
		}
	}
	if err = errors.Join(err, writeScript(dir, "mktemp", mktempScript)); err != nil {
		return nil, "", fmt.Errorf("prepare commands for the sandbox: %w", err)
	}
	return with, dir, nil
}

func writeScript(dir, name, script string) error {
	file := filepath.Join(dir, name)
	if have, err := os.ReadFile(file); err == nil && string(have) == script {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	next, err := os.CreateTemp(dir, name+".*") // others may be starting a command too
	if err != nil {
		return err
	}
	_, err = next.WriteString(script)
	if err = errors.Join(err, next.Chmod(0o700), next.Close()); err == nil {
		err = os.Rename(next.Name(), file)
	}
	if err != nil {
		_ = os.Remove(next.Name())
	}
	return err
}
