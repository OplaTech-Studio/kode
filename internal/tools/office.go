package tools

import "regexp"

// officeCommand starts LibreOffice, which ends or hangs without a word where the sandbox
// closes what it needs, and officeSaidWhy is what stands there when it did not.
var (
	officeCommand = regexp.MustCompile(`\b(?:soffice|libreoffice|lowriter|localc|limpress)\b`)
	officeSaidWhy = regexp.MustCompile(`not found|was not converted to`)
)

// officeNote tells what works in its place. On Linux the sandbox brings a soffice that
// converts, see sandbox.Wrap.
func officeNote(goos string) string {
	if goos == "linux" {
		return "[LibreOffice only converts files in the sandbox of your commands: soffice --headless --convert-to pdf --outdir DIR FILE... " +
			"(or xlsx, csv, png; formulas are worked out anew). Look at the pages with pdftoppm and read_file.]"
	}
	return "[LibreOffice cannot start in the sandbox of your commands: it wants to write to /tmp and to open a socket. Do not try it again. " +
		"Check the file with a library, such as python-docx, openpyxl or python-pptx, and tell the user that nobody has looked at its pages. " +
		"openpyxl does not calculate, and a value that you wrote beside a formula says nothing about the formula: work the formulas out as they stand in the file, " +
		"with the Python package formulas or an evaluator of your own, and look for errors such as #N/A.]"
}
