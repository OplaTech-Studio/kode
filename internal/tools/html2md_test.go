package tools_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// html2mdCase is one page and the Markdown a reader of the converted document
// must end up with.
type html2mdCase struct {
	name string
	html string
	base string
	want string
}

func runHTML2MDCases(t *testing.T, cases []html2mdCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			md, err := tools.HTMLToMarkdown(t.Context(), tc.html, tc.base)
			if err != nil {
				t.Fatalf("HTMLToMarkdown(%q): %v", tc.html, err)
			}
			if md != tc.want {
				t.Errorf("HTMLToMarkdown(%q) =\n%q\nwant\n%q", tc.html, md, tc.want)
			}
		})
	}
}

// Tables, definition lists, rules, quotes, line breaks and images carry their
// structure into the Markdown a caller reads.
func TestHTMLToMarkdownKeepsBlockStructure(t *testing.T) {
	t.Parallel()
	runHTML2MDCases(t, []html2mdCase{
		{
			name: "table cells on one row stay apart",
			html: `<table><tr><th>Name</th><th>Notes</th></tr><tr><td>alpha</td><td>one</td></tr></table>`,
			want: "Name | Notes\nalpha | one",
		},
		{
			name: "blocks in a cell stay in its row",
			html: `<table><tr><td><p>Apple</p></td><td><p>10</p></td></tr><tr><td><div>Pear<br>green</div></td><td><ul><li>20<li>30</ul></td></tr></table>`,
			want: "Apple | 10\nPear green | - 20 - 30",
		},
		{
			name: "a page laid out in a table keeps its lines",
			html: `<table><tr><td><h1>News</h1><p>one</p><p>two</p><pre>x</pre><table><tr><td>a<td>b</table></td></tr></table>`,
			want: "# News\n\none\n\ntwo\n\n```\nx\n```\n\na | b",
		},
		{
			name: "so does one whose cell is long",
			html: `<table><tr><td><p>` + strings.Repeat("word ", 70) + `</p><p>next</p></td></tr></table>`,
			want: strings.TrimSpace(strings.Repeat("word ", 70)) + "\n\nnext",
		},
		{
			name: "a paragraph in an item goes beside its bullet",
			html: `<ul><li><p>one</p></li><li><div>two</div><ul><li>deep</li></ul></li></ul><ol><li><p>first</p><p>more</p></li></ol>`,
			want: "- one\n\n- two\n\n  - deep\n\n1. first\n\nmore",
		},
		{
			name: "options and buttons stay apart",
			html: `<p>City <select><option>Hanoi</option><option>Hue</option></select><button>Send</button><button>Stop</button></p>`,
			want: "City Hanoi Hue Send Stop",
		},
		{
			name: "definition term and description on their own lines",
			html: `<dl><dt>Term</dt><dd>Definition</dd></dl>`,
			want: "Term\nDefinition",
		},
		{
			name: "horizontal rule between paragraphs",
			html: `<p>above</p><hr><p>below</p>`,
			want: "above\n\n---\n\nbelow",
		},
		{
			name: "quoted text keeps its prefix",
			html: `<blockquote>Quoted line</blockquote>`,
			want: "> Quoted line",
		},
		{
			name: "every line of a quote is quoted, and nothing after it",
			html: `<p>before</p><blockquote><p>one<br>two</p><ul><li>a</li></ul><blockquote>deep</blockquote><p>last</p></blockquote><p>after</p>`,
			want: "before\n\n> one\n> two\n>\n> - a\n>\n> > deep\n>\n> last\n\nafter",
		},
		{
			name: "a quote left open goes on to the end, an empty one leaves nothing",
			html: `<blockquote></blockquote><p>a</p><blockquote><pre>x

y</pre><p>b</p>`,
			want: "a\n\n> ```\n> x\n>\n> y\n> ```\n>\n> b",
		},
		{
			name: "a link around a heading becomes the link of the heading",
			html: `<a href="https://e.com/x"><h3>Title</h3><p>text</p></a><p>next</p>`,
			want: "### [Title](https://e.com/x)\n\ntext\n\nnext",
		},
		{
			name: "a pre left open starts its fence on a line of its own",
			html: `<p>text<pre>x`,
			want: "text\n\n```\nx\n```",
		},
		{
			name: "a line break splits the paragraph",
			html: `<p>line1<br>line2</p>`,
			want: "line1\nline2",
		},
		{
			name: "image alt text stands in, an image without alt leaves nothing",
			html: `<p><img alt="A cat" src="cat.png"> and <img alt="" src="x.png"> here</p>`,
			want: "[image: A cat] and here",
		},
	})
}

// Preformatted and inline code keep their text exactly, and a fence or a
// backtick inside the text cannot break out of it.
func TestHTMLToMarkdownKeepsCodeTextIntact(t *testing.T) {
	t.Parallel()
	runHTML2MDCases(t, []html2mdCase{
		{
			name: "line break inside a code block starts a new line",
			html: `<pre>one<br>two</pre>`,
			want: "```\none\ntwo\n```",
		},
		{
			name: "a code block inside a code block stays one block",
			html: `<pre>outer<pre>inner</pre>tail</pre>`,
			want: "```\nouterinnertail\n```",
		},
		{
			name: "code block inside inline code closes the inline code first",
			html: `<p><code>a<pre>x</pre>b</code></p>`,
			want: "`a`\n\n```\nx\n```\n\nb",
		},
		{
			name: "code block left open runs to the end of the page",
			html: `<p>see</p><pre>code`,
			want: "see\n\n```\ncode\n```",
		},
		{
			name: "inline code of blanks leaves nothing behind",
			html: `<p>a <code>   </code>b</p>`,
			want: "a b",
		},
		{
			name: "inline code with backticks is fenced wider and padded",
			html: "<p><code>`x`</code></p>",
			want: "`` `x` ``",
		},
		{
			name: "line break inside inline code becomes a space",
			html: `<p><code>a<br>b</code></p>`,
			want: "`a b`",
		},
		{
			name: "inline code left open runs to the end of the page",
			html: `<p>see <code>x`,
			want: "see `x`",
		},
	})
}

// A link survives the markup inside its label and is dropped when its target
// is not a link a reader can follow.
func TestHTMLToMarkdownHandlesLinksAndTheirTargets(t *testing.T) {
	t.Parallel()

	t.Run("labels", func(t *testing.T) {
		t.Parallel()
		const base = "https://e.com/"
		runHTML2MDCases(t, []html2mdCase{
			{
				name: "an empty label leaves the target as text",
				html: `<a href="/x"></a>`,
				base: base,
				want: "https://e.com/x",
			},
			{
				name: "an empty href and label leave nothing",
				html: `<p>a<a href=""> </a>b</p>`,
				want: "ab",
			},
			{
				name: "an anchor inside an anchor closes the first",
				html: `<a href="/one">One<a href="/two">Two</a></a>`,
				base: base,
				want: "[One](https://e.com/one)[Two](https://e.com/two)",
			},
			{
				name: "a heading inside a link closes it first",
				html: `<a href="/x">label<h1>Title</h1></a>`,
				base: base,
				want: "[label](https://e.com/x)\n\n# Title",
			},
			{
				name: "a heading left open inside a link still closes it",
				html: `<h1><a href="/x">Title</h1>`,
				base: base,
				want: "# [Title](https://e.com/x)",
			},
			{
				name: "inline code inside a link stays in the label",
				html: `<a href="/x"><code>abc</a>`,
				base: base,
				want: "[`abc`](https://e.com/x)",
			},
			{
				name: "a rule inside a link closes it first",
				html: `<a href="/x">A<hr>B</a>`,
				base: base,
				want: "[A](https://e.com/x)\n\n---\n\nB",
			},
			{
				name: "a code block inside a link closes it first",
				html: `<a href="/x">label<pre>code</pre></a>`,
				base: base,
				want: "[label](https://e.com/x)\n\n```\ncode\n```",
			},
			{
				name: "definition terms inside a link stay one label",
				html: `<a href="/x"><dt>First</dt><dt>Second</dt></a>`,
				base: base,
				want: "[First Second](https://e.com/x)",
			},
			{
				name: "a line break inside a link becomes a space",
				html: `<a href="/x">one<br>two</a>`,
				base: base,
				want: "[one two](https://e.com/x)",
			},
			{
				name: "a link left open runs to the end of the page",
				html: `<a href="/x">label`,
				base: base,
				want: "[label](https://e.com/x)",
			},
			{
				name: "brackets in the label are escaped",
				html: `<a href="/x">a [b] c</a>`,
				base: base,
				want: `[a \[b\] c](https://e.com/x)`,
			},
		})
	})

	t.Run("refused targets keep only the label", func(t *testing.T) {
		t.Parallel()
		runHTML2MDCases(t, []html2mdCase{
			{name: "blank href", html: `<a href="  ">label</a>`, base: "https://e.com/", want: "label"},
			{name: "control character inside href", html: `<a href="https://e.com/a&#9;b">link</a>`, want: "link"},
			{name: "href that is not a URL", html: `<a href="https://[bad">bad link</a>`, base: "https://e.com/", want: "bad link"},
			{name: "scheme a reader cannot follow", html: `<a href="ftp://e.com/f">f</a>`, base: "https://e.com/", want: "f"},
			{name: "relative href without a base", html: `<a href="/rel">rel</a>`, want: "rel"},
			{name: "fragment without a base still works", html: `<a href="#frag">Go</a>`, want: "[Go](#frag)"},
		})
	})
}

// Real pages write attributes loosely: unquoted values, spaces around the
// equal sign, a slash where a space belongs, and a tag that ends at the end of
// the page.
func TestHTMLToMarkdownReadsLooseAttributes(t *testing.T) {
	t.Parallel()
	const base = "https://e.com/start/"
	runHTML2MDCases(t, []html2mdCase{
		{
			name: "unquoted href resolves against the base",
			html: `<a href=/docs/install>guide</a>`,
			base: base,
			want: "[guide](https://e.com/docs/install)",
		},
		{
			name: "spaces around the equal signs",
			html: `<a href = "/x" class = "c">t</a>`,
			base: base,
			want: "[t](https://e.com/x)",
		},
		{
			name: "an attribute without a name does not swallow the next one",
			html: `<a =junk href="/x">t</a>`,
			base: base,
			want: "[t](https://e.com/x)",
		},
		{
			name: "an anchor still open at the end of the page",
			html: `<a href='/x'`,
			base: base,
			want: "https://e.com/x",
		},
		{
			name: "a slash with no space before the next attribute",
			html: `<img/alt="A cat">`,
			want: "[image: A cat]",
		},
		{
			name: "a slash and a space before the closing bracket",
			html: `<img alt="A cat" / >`,
			want: "[image: A cat]",
		},
	})
}

// Broken and foreign markup never leaks into the Markdown and never takes the
// text around it with it.
func TestHTMLToMarkdownSurvivesBrokenMarkup(t *testing.T) {
	t.Parallel()
	runHTML2MDCases(t, []html2mdCase{
		{
			name: "a comment that is never closed hides nothing after it",
			html: `<p>a</p><!-- unclosed tail`,
			want: "a",
		},
		{
			name: "a CDATA section is read as text",
			html: `<p>a</p><![CDATA[if a < b]]><p>c</p>`,
			want: "a\n\nif a < b\n\nc",
		},
		{
			name: "a CDATA section left open is read as text",
			html: `<p>a</p><![CDATA[tail`,
			want: "a\n\ntail",
		},
		{
			name: "a blank after the closing slash is still a closing tag",
			html: `<p>a</ p>`,
			want: "a",
		},
		{
			name: "a closing tag without a name stays text",
			html: `<p>a</>b</p>`,
			want: "a</>b",
		},
		{
			name: "a lone less than sign stays text",
			html: `<p>a < 3 b</p>`,
			want: "a < 3 b",
		},
		{
			name: "a closing tag with a quoted bracket ends where the quote ends",
			html: `<p>a</p class="x>y">b</p>`,
			want: "a\n\nb",
		},
		{
			name: "a closing tag cut off at the end of the page clamps it",
			html: `<p>text</p`,
			want: "text",
		},
		{
			name: "a tag cut off after its name",
			html: `<p>a</p><div `,
			want: "a",
		},
		{
			name: "a blank between words is one space",
			html: `<p>hello<b> </b>world</p>`,
			want: "hello world",
		},
	})
}

// Elements a reader must never see are stripped however they are nested or
// left open, and the text after them still arrives.
func TestHTMLToMarkdownStripsSuppressedElementsAndRawText(t *testing.T) {
	t.Parallel()
	runHTML2MDCases(t, []html2mdCase{
		{
			name: "a suppressed element inside another one",
			html: `<noscript><p><svg><g>hidden</g></svg></p></noscript><p>seen</p>`,
			want: "seen",
		},
		{
			name: "a self-closing suppressed element does not swallow the rest",
			html: `<svg/><p>after</p>`,
			want: "after",
		},
		{
			name: "a script with no closing tag runs to the end of the page",
			html: `<p>a</p><script>x = 1`,
			want: "a",
		},
		{
			name: "a script whose closing tag is cut off at the end",
			html: `<p>before</p><script>x</script`,
			want: "before",
		},
		{
			name: "a script that ends on a less than sign",
			html: `<p>ok</p><script>x<`,
			want: "ok",
		},
		{
			name: "a less than sign inside a script is not a tag",
			html: `<p>ok</p><script>if (a<b) {}</script><p>after</p>`,
			want: "ok\n\nafter",
		},
	})
}
