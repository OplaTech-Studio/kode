package ui

// mathSigns are the commands that are one character, with a space around those that
// relate and connect.
var mathSigns = map[string]string{
	"alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ", "epsilon": "ε", "varepsilon": "ε", "zeta": "ζ", "eta": "η",
	"theta": "θ", "vartheta": "ϑ", "iota": "ι", "kappa": "κ", "lambda": "λ", "mu": "μ", "nu": "ν", "xi": "ξ", "pi": "π",
	"rho": "ρ", "varrho": "ϱ", "sigma": "σ", "varsigma": "ς", "tau": "τ", "upsilon": "υ", "phi": "φ", "varphi": "φ",
	"chi": "χ", "psi": "ψ", "omega": "ω", "Gamma": "Γ", "Delta": "Δ", "Theta": "Θ", "Lambda": "Λ", "Xi": "Ξ", "Pi": "Π",
	"Sigma": "Σ", "Upsilon": "Υ", "Phi": "Φ", "Psi": "Ψ", "Omega": "Ω",
	"sum": "∑", "prod": "∏", "int": "∫", "iint": "∬", "iiint": "∭", "oint": "∮", "bigcup": "⋃", "bigcap": "⋂",
	"bigoplus": "⨁", "bigotimes": "⨂", "partial": "∂", "nabla": "∇", "infty": "∞", "ell": "ℓ", "hbar": "ℏ", "Re": "ℜ", "Im": "ℑ",
	"aleph": "ℵ", "emptyset": "∅", "varnothing": "∅", "forall": "∀", "exists": "∃", "nexists": "∄", "neg": "¬", "lnot": "¬",
	"top": "⊤", "bot": "⊥", "intercal": "ᵀ", "angle": "∠", "triangle": "△", "square": "□", "star": "⋆", "ast": "∗", "circ": "∘", "bullet": "•",
	"cdot": " · ", "times": " × ", "div": " ÷ ", "pm": " ± ", "mp": " ∓ ", "odot": " ⊙ ", "oplus": " ⊕ ", "otimes": " ⊗ ",
	"cup": " ∪ ", "cap": " ∩ ", "setminus": " ∖ ", "wedge": " ∧ ", "land": " ∧ ", "vee": " ∨ ", "lor": " ∨ ",
	"le": " ≤ ", "leq": " ≤ ", "leqslant": " ≤ ", "ge": " ≥ ", "geq": " ≥ ", "geqslant": " ≥ ", "ne": " ≠ ", "neq": " ≠ ", "ll": " ≪ ", "gg": " ≫ ",
	"approx": " ≈ ", "equiv": " ≡ ", "sim": " ∼ ", "simeq": " ≃ ", "cong": " ≅ ", "propto": " ∝ ", "coloneqq": " ≔ ", "triangleq": " ≜ ",
	"in": " ∈ ", "notin": " ∉ ", "ni": " ∋ ", "subset": " ⊂ ", "subseteq": " ⊆ ", "supset": " ⊃ ", "supseteq": " ⊇ ", "perp": " ⊥ ", "parallel": " ∥ ", "mid": " ∣ ",
	"varpi": "ϖ", "coprod": "∐", "therefore": " ∴ ", "because": " ∵ ", "wp": "℘", "degree": "°", "dagger": "†", "ddagger": "‡", "checkmark": "✓",
	"blacksquare": "■", "Box": "□", "diamond": "⋄", "Diamond": "◇", "dotsc": "…", "dotsb": "⋯", "colon": ": ",
	"ominus": " ⊖ ", "sqcup": " ⊔ ", "amalg": " ⨿ ", "prec": " ≺ ", "succ": " ≻ ", "preceq": " ⪯ ", "succeq": " ⪰ ", "nmid": " ∤ ", "models": " ⊨ ", "vdash": " ⊢ ",
	"lesssim": " ≲ ", "gtrsim": " ≳ ", "doteq": " ≐ ", "coloneq": " ≔ ", "eqqcolon": " ≕ ", "bmod": " mod ",
	"longleftarrow": " ⟵ ", "Longrightarrow": " ⟹ ", "Longleftarrow": " ⟸ ", "longleftrightarrow": " ⟷ ", "Longleftrightarrow": " ⟺ ", "longmapsto": " ⟼ ", "impliedby": " ⟸ ",
	"Uparrow": "⇑", "Downarrow": "⇓", "nearrow": "⇗", "searrow": "⇘", "swarrow": "⇙", "nwarrow": "⇖", "hookrightarrow": " → ", "rightleftharpoons": " ⇌ ",
	"to": " → ", "rightarrow": " → ", "longrightarrow": " ⟶ ", "leftarrow": " ← ", "gets": " ← ", "leftrightarrow": " ⟷ ", "mapsto": " ↦ ",
	"Rightarrow": " ⇒ ", "implies": " ⇒ ", "Leftarrow": " ⇐ ", "Leftrightarrow": " ⇔ ", "iff": " ⇔ ", "uparrow": "↑", "downarrow": "↓",
	"ldots": "…", "dots": "…", "cdots": "⋯", "vdots": "⋮", "ddots": "⋱", "prime": "′",
	"langle": "⟨", "rangle": "⟩", "lvert": "|", "rvert": "|", "vert": "|", "lVert": "‖", "rVert": "‖", "Vert": "‖", "|": "‖",
	"lfloor": "⌊", "rfloor": "⌋", "lceil": "⌈", "rceil": "⌉", "lbrace": "{", "rbrace": "}", "{": "{", "}": "}", "lbrack": "[", "rbrack": "]",
	",": " ", ":": " ", ";": " ", " ": " ", "!": "", "quad": "  ", "qquad": "    ", "%": "%", "$": "$", "#": "#", "&": "&", "_": "_", "backslash": "\\",
}

// mathMarks are the accents, as combining characters.
var mathMarks = map[string]string{
	"hat": "\u0302", "widehat": "\u0302", "bar": "\u0304", "overline": "\u0304", "tilde": "\u0303", "widetilde": "\u0303",
	"check": "\u030C", "breve": "\u0306", "acute": "\u0301", "grave": "\u0300", "mathring": "\u030A", "overrightarrow": "\u20D7", "cancel": "\u0336",
	"vec": "\u20D7", "dot": "\u0307", "ddot": "\u0308", "underline": "\u0332",
}

var mathNames = map[string]bool{
	"log": true, "ln": true, "lg": true, "exp": true, "sin": true, "cos": true, "tan": true, "cot": true, "sec": true, "csc": true,
	"arcsin": true, "arccos": true, "arctan": true, "sinh": true, "cosh": true, "tanh": true, "max": true, "min": true, "sup": true, "inf": true,
	"lim": true, "limsup": true, "liminf": true, "argmax": true, "argmin": true, "det": true, "dim": true, "ker": true, "deg": true, "gcd": true,
	"rank": true, "tr": true, "Pr": true, "arg": true, "diag": true, "softmax": true, "sgn": true, "hom": true,
}

// mathNot are the signs that \not strikes out.
var mathNot = map[string]string{"=": " ≠ ", "in": " ∉ ", "subset": " ⊄ ", "subseteq": " ⊈ ", "equiv": " ≢ ", "exists": "∄", "mid": " ∤ ", "sim": " ≁ ", "approx": " ≉ ", "<": " ≮ ", ">": " ≯ "}

// mathLimits are the names that have what is below them right under them.
var mathLimits = map[string]bool{"max": true, "min": true, "sup": true, "inf": true, "lim": true, "limsup": true, "liminf": true, "argmax": true, "argmin": true}

var mathDouble = map[string]string{"R": "ℝ", "N": "ℕ", "Z": "ℤ", "Q": "ℚ", "C": "ℂ", "E": "𝔼", "P": "ℙ", "1": "𝟙", "H": "ℍ", "F": "𝔽", "B": "𝔹", "V": "𝕍", "I": "𝕀"}

// The characters that Unicode has above and below the line.
var (
	mathAbove = mathShifted("0123456789+−=()abcdefghijklmnoprstuvwxyzABDEGHIJKLMNOPRTUVWαβγδεθφχ⊤′∗ᵀ/ ",
		"⁰¹²³⁴⁵⁶⁷⁸⁹⁺⁻⁼⁽⁾ᵃᵇᶜᵈᵉᶠᵍʰⁱʲᵏˡᵐⁿᵒᵖʳˢᵗᵘᵛʷˣʸᶻᴬᴮᴰᴱᴳᴴᴵᴶᴷᴸᴹᴺᴼᴾᴿᵀᵁⱽᵂᵅᵝᵞᵟᵋᶿᵠᵡᵀ′*ᵀᐟ ")
	mathBelow = mathShifted("0123456789+−=()aehijklmnoprstuvxβγρφχ ",
		"₀₁₂₃₄₅₆₇₈₉₊₋₌₍₎ₐₑₕᵢⱼₖₗₘₙₒₚᵣₛₜᵤᵥₓᵦᵧᵨᵩᵪ ")
)

func mathShifted(from, to string) map[rune]rune {
	out, shifted := map[rune]rune{}, []rune(to)
	for i, r := range []rune(from) {
		out[r] = shifted[i]
	}
	return out
}
