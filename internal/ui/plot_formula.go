package ui

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// formula is a parsed expression: its value for the names in env.
type formula func(env map[string]float64) float64

var formulaFuncs = map[string]func(float64) float64{
	"sin": math.Sin, "cos": math.Cos, "tan": math.Tan, "asin": math.Asin, "acos": math.Acos, "atan": math.Atan,
	"sinh": math.Sinh, "cosh": math.Cosh, "tanh": math.Tanh, "exp": math.Exp, "ln": math.Log, "log": math.Log,
	"log10": math.Log10, "log2": math.Log2, "sqrt": math.Sqrt, "abs": math.Abs, "floor": math.Floor,
	"ceil": math.Ceil, "round": math.Round, "cbrt": math.Cbrt, "erf": math.Erf, "gamma": math.Gamma,
	"arcsin": math.Asin, "arccos": math.Acos, "arctan": math.Atan,
	"sigmoid":   func(v float64) float64 { return 1 / (1 + math.Exp(-v)) },
	"softplus":  func(v float64) float64 { return math.Log1p(math.Exp(v)) },
	"relu":      func(v float64) float64 { return max(0, v) },
	"step":      func(v float64) float64 { return truth(v >= 0) },
	"heaviside": func(v float64) float64 { return truth(v >= 0) },
	"sign": func(v float64) float64 {
		switch {
		case v > 0:
			return 1
		case v < 0:
			return -1
		}
		return 0
	},
}

var formulaFuncs2 = map[string]func(a, b float64) float64{
	"atan2": math.Atan2, "pow": math.Pow, "min": math.Min, "max": math.Max, "mod": math.Mod, "hypot": math.Hypot,
}

var formulaFuncs3 = map[string]func(a, b, c float64) float64{
	"clip":  func(v, lo, hi float64) float64 { return min(hi, max(lo, v)) },
	"where": either,
	"if":    either,
}

// A condition is 1 where it holds and 0 where it does not.
func truth(is bool) float64 {
	if is {
		return 1
	}
	return 0
}

func either(cond, a, b float64) float64 {
	if cond != 0 {
		return a
	}
	return b
}

var formulaConsts = map[string]float64{"pi": math.Pi, "π": math.Pi, "tau": 2 * math.Pi, "e": math.E}

var errFormula = errors.New("not a formula")

const maxFormulaDepth = 100

type formulaParser struct {
	rest  string
	known func(string) bool
	// curve reports a known name that stands for a curve and not for a number.
	curve func(string) bool
	depth int
}

// formulaSigns are other ways to write the same.
var formulaSigns = []string{
	"**", "^", "·", "*", "×", "*", "−", "-", "²", "^2", "³", "^3", "<=", "≤", ">=", "≥", "==", "=", "!=", "≠",
	"np.", "", "numpy.", "", "math.", "", "Math.", "", "log_2", "log2", "log_10", "log10",
}

// parseFormula parses an expression with + - * / ^ !, functions, conditions, and the
// names that known accepts. "2x" and "2(x+1)" multiply; "x if x > 0 else 0" and
// "x > 0 ? x : 0" choose.
func parseFormula(s string, known func(string) bool) (formula, error) {
	return parseFormulaBeside(s, known, func(string) bool { return false })
}

// parseFormulaBeside is parseFormula among curves that may have the name of a function: in
// sin = sin(x) the second one is the function.
func parseFormulaBeside(s string, known, curve func(string) bool) (formula, error) {
	p := &formulaParser{curve: curve, rest: strings.NewReplacer(formulaSigns...).Replace(s), known: known}
	f, err := p.choice()
	if err == nil && p.peek() != 0 {
		err = errFormula
	}
	return f, err
}

func (p *formulaParser) peek() rune {
	p.rest = strings.TrimLeft(p.rest, " \t")
	for _, r := range p.rest {
		return r
	}
	return 0
}

func (p *formulaParser) take(r rune) bool {
	if p.peek() != r {
		return false
	}
	p.rest = p.rest[len(string(r)):]
	return true
}

// takeWord takes a word that is no name.
func (p *formulaParser) takeWord(word string) bool {
	p.peek()
	rest, ok := strings.CutPrefix(p.rest, word)
	if !ok || rest != "" && !strings.ContainsAny(rest[:1], " (") {
		return false
	}
	p.rest = rest
	return true
}

// choice is a value that may depend on a condition.
func (p *formulaParser) choice() (formula, error) {
	a, err := p.compare()
	if err != nil {
		return nil, err
	}
	cond, yes, no := a, a, formula(nil)
	switch {
	case p.takeWord("if"):
		if cond, err = p.compare(); err == nil && !p.takeWord("else") {
			err = errFormula
		}
	case p.take('?'):
		if yes, err = p.choice(); err == nil && !p.take(':') {
			err = errFormula
		}
	default:
		return a, nil
	}
	if err == nil {
		no, err = p.choice()
	}
	return func(env map[string]float64) float64 {
		if cond(env) != 0 {
			return yes(env)
		}
		return no(env)
	}, err
}

var formulaTests = map[rune]func(a, b float64) bool{
	'<': func(a, b float64) bool { return a < b }, '>': func(a, b float64) bool { return a > b },
	'≤': func(a, b float64) bool { return a <= b }, '≥': func(a, b float64) bool { return a >= b },
	'=': func(a, b float64) bool { return a == b }, '≠': func(a, b float64) bool { return a != b },
}

// compare is a sum or a condition: 0 < x < 1.
func (p *formulaParser) compare() (formula, error) {
	a, err := p.sum()
	holds := formula(nil)
	for err == nil {
		sign := p.peek()
		test, ok := formulaTests[sign]
		if !ok {
			if holds != nil {
				a = holds
			}
			return a, nil
		}
		p.take(sign)
		left, before, b := a, holds, formula(nil)
		b, err = p.sum()
		holds = func(env map[string]float64) float64 {
			return truth(test(left(env), b(env)) && (before == nil || before(env) != 0))
		}
		a = b
	}
	return nil, err
}

func (p *formulaParser) sum() (formula, error) {
	if p.depth++; p.depth > maxFormulaDepth {
		return nil, errFormula
	}
	defer func() { p.depth-- }()
	a, err := p.product()
	for err == nil {
		sign := 1.0
		if p.take('-') {
			sign = -1
		} else if !p.take('+') {
			return a, nil
		}
		left, b := a, formula(nil)
		b, err = p.product()
		a = func(env map[string]float64) float64 { return left(env) + sign*b(env) }
	}
	return nil, err
}

func (p *formulaParser) product() (formula, error) {
	a, err := p.signed()
	for err == nil {
		divide := false
		switch r := p.peek(); {
		case r == '*' || r == '/':
			divide = p.take('/')
			p.take('*')
		case strings.HasPrefix(p.rest, "if ") || strings.HasPrefix(p.rest, "else ") || strings.HasPrefix(p.rest, "if(") || strings.HasPrefix(p.rest, "else("):
			return a, nil
		case r == '(' || r == '√' || unicode.IsLetter(r):
		default:
			return a, nil
		}
		left, b := a, formula(nil)
		b, err = p.signed()
		if divide {
			a = func(env map[string]float64) float64 { return left(env) / b(env) }
		} else {
			a = func(env map[string]float64) float64 { return left(env) * b(env) }
		}
	}
	return nil, err
}

func (p *formulaParser) signed() (formula, error) {
	if p.depth++; p.depth > maxFormulaDepth {
		return nil, errFormula
	}
	defer func() { p.depth-- }()
	if p.take('-') {
		f, err := p.signed()
		return func(env map[string]float64) float64 { return -f(env) }, err
	}
	p.take('+')
	base, err := p.atom()
	for err == nil && p.take('!') {
		n := base
		base = func(env map[string]float64) float64 { return math.Gamma(n(env) + 1) }
	}
	if err != nil || !p.take('^') {
		return base, err
	}
	exponent, err := p.signed()
	return func(env map[string]float64) float64 { return math.Pow(base(env), exponent(env)) }, err
}

func (p *formulaParser) atom() (formula, error) {
	r := p.peek()
	switch {
	case p.take('('):
		f, err := p.choice()
		if err == nil && !p.take(')') {
			err = errFormula
		}
		return f, err
	case unicode.IsDigit(r) || r == '.':
		return p.number()
	case p.take('√'):
		f, err := p.atom()
		return func(env map[string]float64) float64 { return math.Sqrt(f(env)) }, err
	case !unicode.IsLetter(r):
		return nil, errFormula
	}
	end := strings.IndexFunc(p.rest, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
	if end < 0 {
		end = len(p.rest)
	}
	name := p.rest[:end]
	p.rest = p.rest[end:]
	if p.known(name) && (!p.curve(name) || !strings.HasPrefix(p.rest, "(") || !isFunction(name)) {
		return func(env map[string]float64) float64 { return env[name] }, nil
	}
	if v, ok := formulaConsts[strings.ToLower(name)]; ok {
		return func(map[string]float64) float64 { return v }, nil
	}
	if _, ok := formulaFuncs[name]; ok && p.take('^') { // sin^2(x)
		power, err := p.number()
		if err != nil {
			return nil, err
		}
		f, err := p.call(name)
		return func(env map[string]float64) float64 { return math.Pow(f(env), power(env)) }, err
	}
	if p.peek() != '(' {
		return p.letters(name)
	}
	return p.call(strings.ToLower(name))
}

func isFunction(name string) bool {
	name = strings.ToLower(name)
	return formulaFuncs[name] != nil || formulaFuncs2[name] != nil || formulaFuncs3[name] != nil
}

// letters is a product of names of one letter: xy, πx.
func (p *formulaParser) letters(name string) (formula, error) {
	product := func(map[string]float64) float64 { return 1 }
	for _, r := range name {
		before, one := product, string(r)
		v, isConst := formulaConsts[one]
		switch {
		case p.known(one):
			product = func(env map[string]float64) float64 { return before(env) * env[one] }
		case isConst:
			product = func(env map[string]float64) float64 { return before(env) * v }
		default:
			return nil, errFormula
		}
	}
	return product, nil
}

func (p *formulaParser) number() (formula, error) {
	end := 0
	for end < len(p.rest) && (p.rest[end] >= '0' && p.rest[end] <= '9' || p.rest[end] == '.' && (end+1 == len(p.rest) || p.rest[end+1] != '.')) {
		end++
	}
	// 1e-3, but not 2e: that is twice e.
	if m := len(p.rest); end+1 < m && (p.rest[end] == 'e' || p.rest[end] == 'E') {
		digits := end + 1
		if p.rest[digits] == '-' || p.rest[digits] == '+' {
			digits++
		}
		if to := digits; to < m && p.rest[to] >= '0' && p.rest[to] <= '9' {
			for to < m && p.rest[to] >= '0' && p.rest[to] <= '9' {
				to++
			}
			end = to
		}
	}
	v, err := strconv.ParseFloat(p.rest[:end], 64)
	p.rest = p.rest[end:]
	return func(map[string]float64) float64 { return v }, err
}

func (p *formulaParser) call(name string) (formula, error) {
	var args []formula
	for next := p.take('('); next; next = p.take(',') {
		a, err := p.choice()
		if err != nil {
			return nil, err
		}
		args = append(args, a)
	}
	if !p.take(')') || len(args) == 0 {
		return nil, errFormula
	}
	a := args[0]
	if f, ok := formulaFuncs[name]; ok && len(args) == 1 {
		return func(env map[string]float64) float64 { return f(a(env)) }, nil
	}
	if f, ok := formulaFuncs3[name]; ok && len(args) == 3 {
		return func(env map[string]float64) float64 { return f(a(env), args[1](env), args[2](env)) }, nil
	}
	f, ok := formulaFuncs2[name]
	if !ok || len(args) != 2 && (len(args) < 2 || name != "min" && name != "max") {
		return nil, errFormula
	}
	return func(env map[string]float64) float64 {
		v := a(env)
		for _, b := range args[1:] {
			v = f(v, b(env))
		}
		return v
	}, nil
}
