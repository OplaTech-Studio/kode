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
	"ceil": math.Ceil, "round": math.Round,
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

var formulaConsts = map[string]float64{"pi": math.Pi, "π": math.Pi, "tau": 2 * math.Pi, "e": math.E}

var errFormula = errors.New("not a formula")

const maxFormulaDepth = 100

type formulaParser struct {
	rest  string
	known func(string) bool
	depth int
}

// parseFormula parses an expression with + - * / ^, functions, and the names
// that known accepts. "2x" and "2(x+1)" multiply.
func parseFormula(s string, known func(string) bool) (formula, error) {
	p := &formulaParser{rest: strings.NewReplacer("**", "^", "·", "*", "×", "*", "−", "-", "²", "^2", "³", "^3").Replace(s), known: known}
	f, err := p.sum()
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
		case r == '(' || unicode.IsLetter(r):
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
		f, err := p.sum()
		if err == nil && !p.take(')') {
			err = errFormula
		}
		return f, err
	case unicode.IsDigit(r) || r == '.':
		return p.number()
	case !unicode.IsLetter(r):
		return nil, errFormula
	}
	end := strings.IndexFunc(p.rest, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
	if end < 0 {
		end = len(p.rest)
	}
	name := p.rest[:end]
	p.rest = p.rest[end:]
	if p.known(name) {
		return func(env map[string]float64) float64 { return env[name] }, nil
	}
	if v, ok := formulaConsts[strings.ToLower(name)]; ok {
		return func(map[string]float64) float64 { return v }, nil
	}
	return p.call(strings.ToLower(name))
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
	if !p.take('(') {
		return nil, errFormula
	}
	a, err := p.sum()
	if err != nil {
		return nil, err
	}
	if f, ok := formulaFuncs[name]; ok && p.take(')') {
		return func(env map[string]float64) float64 { return f(a(env)) }, nil
	}
	f, ok := formulaFuncs2[name]
	if !ok || !p.take(',') {
		return nil, errFormula
	}
	b, err := p.sum()
	if err == nil && !p.take(')') {
		err = errFormula
	}
	return func(env map[string]float64) float64 { return f(a(env), b(env)) }, err
}
