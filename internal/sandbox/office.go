package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// officeScript converts files with LibreOffice as a library (LibreOfficeKit). The
// program itself begins with a socket in /tmp, which the sandbox closes. What is not a
// conversion goes to the program.
const officeScript = `#!/usr/bin/env python3
import ctypes as c, os, shutil, sys, tempfile
from pathlib import Path
from urllib.parse import unquote

args, here = [unquote("/" + a[7:].partition("/")[2]) if a.startswith("file://") else a for a in sys.argv[1:]], Path(__file__).resolve().parent
path = os.pathsep.join(d for d in os.environ.get("PATH", "").split(os.pathsep) if d and Path(d).resolve() != here)
real = shutil.which("soffice", path=path) or shutil.which("libreoffice", path=path)
if not real:
    sys.exit("soffice: not found")
quiet = {"headless", "invisible", "minimized", "nodefault", "nofirststartwizard", "nolockcheck", "nologo", "norestore", "env"}
to, outdir, files, other, i = "", ".", [], False, 0
while i < len(args):
    a = args[i]
    if a in ("--convert-to", "--outdir") and i + 1 < len(args):
        i += 1
        to, outdir = (args[i], outdir) if a == "--convert-to" else (to, args[i])
    elif a.startswith("-"):
        other = other or a.lstrip("-").split("=")[0].split(":")[0] not in quiet
    else:
        files.append(a)
    i += 1
program = Path(real).resolve().parent
lib = next((program / n for n in ("libmergedlo.so", "libsofficeapp.so") if (program / n).exists()), None)
if other or not to or not files or not lib:
    os.execv(real, [real, *args])


class Office(c.Structure):
    pass


class Document(c.Structure):
    pass


class OfficeCalls(c.Structure):
    _fields_ = [("size", c.c_size_t), ("destroy", c.c_void_p), ("load", c.CFUNCTYPE(c.POINTER(Document), c.POINTER(Office), c.c_char_p)),
                ("error", c.CFUNCTYPE(c.c_char_p, c.POINTER(Office)))]


class DocumentCalls(c.Structure):
    _fields_ = [("size", c.c_size_t), ("destroy", c.c_void_p), ("save", c.CFUNCTYPE(c.c_int, c.POINTER(Document), c.c_char_p, c.c_char_p, c.c_char_p))]


Office._fields_ = [("calls", c.POINTER(OfficeCalls))]
Document._fields_ = [("calls", c.POINTER(DocumentCalls))]
tmp = tempfile.mkdtemp(prefix="soffice.")  # a profile of its own, so that two may run at once
user = Path(tmp, "profile", "user")
user.mkdir(parents=True)
# It takes the results that stand in a workbook for true otherwise, whatever the formulas say.
(user / "registrymodifications.xcu").write_text(
    '<?xml version="1.0" encoding="UTF-8"?><oor:items xmlns:oor="http://openoffice.org/2001/registry">'
    '<item oor:path="/org.openoffice.Office.Calc/Formula/Load"><prop oor:name="OOXMLRecalcMode" oor:op="fuse"><value>0</value></prop></item>'
    '<item oor:path="/org.openoffice.Office.Calc/Formula/Load"><prop oor:name="ODFRecalcMode" oor:op="fuse"><value>0</value></prop></item></oor:items>')
os.environ.update(TMPDIR=tmp, XDG_CACHE_HOME=tmp, XDG_CONFIG_HOME=tmp, SAL_USE_VCLPLUGIN="svp")
start = c.CDLL(str(lib)).libreofficekit_hook_2
start.restype, start.argtypes = c.POINTER(Office), [c.c_char_p, c.c_char_p]
office, failed = start(str(program).encode(), Path(tmp, "profile").as_uri().encode()), False
kind, _, options = to.partition(":")
options = options.partition(":")[2]
Path(outdir).mkdir(parents=True, exist_ok=True)
for name in files:
    source = Path(name).resolve()
    target = Path(outdir).resolve() / (source.stem + "." + kind)
    document = office and source.is_file() and office.contents.calls.contents.load(office, source.as_uri().encode())
    if document and document.contents.calls.contents.save(document, target.as_uri().encode(), kind.encode(), options.encode() or None):
        print(f"convert {source} -> {target}")
        continue
    failed = True
    why = office.contents.calls.contents.error(office) if office and source.is_file() else b"no such file"
    print(f"Error: {source} was not converted to {kind}: {(why or b'').decode(errors='replace')}", file=sys.stderr)
shutil.rmtree(tmp, ignore_errors=True)
sys.stdout.flush()
sys.stderr.flush()
os._exit(failed)  # LibreOffice does not always survive its own end
`

// withOffice puts officeScript in front of the PATH of env as soffice and libreoffice
// where both LibreOffice and Python are, in the directory of withMktemp.
func withOffice(env []string, projectTmpDir string) (with []string, dir string, err error) {
	i := slices.IndexFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })
	if i < 0 || projectTmpDir == "" {
		return env, "", nil
	}
	path := strings.TrimPrefix(env[i], "PATH=")
	has := func(name string) bool {
		return slices.ContainsFunc(filepath.SplitList(path), func(d string) bool { _, err := os.Stat(filepath.Join(d, name)); return err == nil })
	}
	if !has("python3") || !has("soffice") && !has("libreoffice") {
		return env, "", nil
	}
	dir = filepath.Join(filepath.Dir(projectTmpDir), "bin")
	if err := errors.Join(writeScript(dir, "soffice", officeScript), writeScript(dir, "libreoffice", officeScript)); err != nil {
		return nil, "", fmt.Errorf("prepare commands for the sandbox: %w", err)
	}
	with = slices.Clone(env)
	with[i] = "PATH=" + dir + string(filepath.ListSeparator) + path
	return with, dir, nil
}
