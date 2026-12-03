package inputrc

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxIncludeDepth is the deepest nesting of $include that the parser follows.
// Readline has no limit, and a file that includes itself crashes it.
const maxIncludeDepth = 16

// Parser is a inputrc parser.
type Parser struct {
	haltOnErr bool
	strict    bool
	name      string
	app       string
	version   string
	term      string
	mode      string
	keymap    string
	line      int
	conds     []bool
	errs      []error
	depth     int
}

// New creates a new inputrc parser.
func New(opts ...Option) *Parser {
	// build parser state
	p := &Parser{
		line:    1,
		version: DefaultVersion,
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Parse parses inputrc data from the reader, passing sets and binding keys to
// h based on the configured options.
func (p *Parser) Parse(r io.Reader, h Handler) error {
	var err error
	// reset parser state
	p.keymap, p.line, p.conds, p.errs = "emacs", 1, append(p.conds[:0], true), nil
	// scan file by lines
	var line []rune
	var i, end int
	s := bufio.NewScanner(r)
	for ; s.Scan(); p.line++ {
		line = []rune(s.Text())
		end = len(line)
		if i = findNonSpace(line, 0, end); i == end {
			continue
		}
		// skip blank/comment
		switch line[i] {
		case 0, '\r', '\n', '#':
			continue
		}
		// next
		if err = p.next(h, line, i, end); err != nil {
			// the errors of an $include are already recorded
			var inc *includeError
			if !errors.As(err, &inc) {
				p.errs = append(p.errs, err)
			}
			if p.haltOnErr {
				return p.result()
			}
		}
	}
	if err = s.Err(); err != nil {
		p.errs = append(p.errs, err)
	}
	return p.result()
}

// result returns the errors of the parse as one error, or nil when there
// are none. It must return a nil error, and not a nil list.
func (p *Parser) result() error {
	if len(p.errs) == 0 {
		return nil
	}
	return errs(slices.Clone(p.errs))
}

// includeError tells the parser that an $include stopped on an error, which
// the parser already recorded.
type includeError struct{}

func (*includeError) Error() string {
	return "included file stopped on an error"
}

// fault returns a parse error at the current line. msg is the wording that
// readline uses for the fault, and can be empty.
func (p *Parser) fault(text string, err error, msg string) *ParseError {
	return &ParseError{
		Name: p.name,
		Line: p.line,
		Text: text,
		Err:  err,
		Msg:  msg,
	}
}

// locate tells h where the current directive is, when h wants to know.
func (p *Parser) locate(h Handler) {
	if l, ok := h.(Locator); ok {
		l.Locate(p.name, p.line)
	}
}

// next handles the next statement.
func (p *Parser) next(h Handler, r []rune, i, end int) error {
	a, b, tok, err := p.readNext(r, i, end)
	if err != nil {
		return err
	}
	switch tok {
	case tokenBind, tokenBindMacro:
		return p.doBind(h, a, b, tok == tokenBindMacro)
	case tokenSet, tokenSetQuoted:
		return p.doSet(h, a, b, tok == tokenSetQuoted)
	case tokenConstruct:
		return p.do(h, a, b)
	}
	return nil
}

// readNext reads the next statement.
func (p *Parser) readNext(r []rune, i, end int) (string, string, token, error) {
	i = findNonSpace(r, i, end)
	switch {
	case r[i] == 's' && grab(r, i+1, end) == 'e' && grab(r, i+2, end) == 't' && unicode.IsSpace(grab(r, i+3, end)):
		// read set
		return p.readSymbols(r, i+4, end, tokenSet, true)
	case r[i] == '$':
		// read construct
		a, b, tok, err := p.readSymbols(r, i, end, tokenConstruct, false)
		if a == "$if" {
			// the test of an $if can hold spaces, as in "version >= 8.0"
			b = ifTest(r, i, end)
		}
		return a, b, tok, err
	}
	// read key seq
	var seq string
	if r[i] == '"' || r[i] == '\'' {
		start := i
		var ok bool
		if i, ok = findStringEnd(r, i, end); !ok {
			text := string(r[start:])
			return "", "", tokenNone, p.fault(text, ErrBindMissingClosingQuote, text+": no closing `\"' in key binding")
		}
		seq = unescapeRunes(r, start+1, i-1)
	} else {
		// readline reads the name up to a space or a colon
		j := i
		for ; j < end && r[j] != ':' && !unicode.IsSpace(r[j]); j++ {
		}
		var err error
		if seq, err = decodeKey(r, i, j); err != nil {
			var msg string
			if errors.Is(err, ErrUnknownModifier) {
				msg = string(r[i:j]) + ": unknown key modifier"
			}
			return "", "", tokenNone, p.fault(string(r), err, msg)
		}
		i = j
	}
	// as readline does, a colon or a space ends the key. If the line ends
	// first, the line has no terminator
	for ; i < end && r[i] != ':' && !unicode.IsSpace(r[i]); i++ {
	}
	if i == end {
		text := strings.TrimSpace(string(r))
		return "", "", tokenNone, p.fault(string(r), ErrMissingColon, text+": no key sequence terminator")
	}
	spaced := r[i] != ':'
	if !spaced {
		i++
	}
	// seek non space
	if i = findNonSpace(r, i, end); i == end || r[i] == '#' {
		return seq, "", tokenNone, nil
	}
	if spaced && r[i] == ':' {
		// a space ended the key, so readline reads the function name as
		// starting with the colon. No function has such a name, so nothing is
		// bound
		return "", "", tokenNone, nil
	}
	// seek
	if r[i] == '"' || r[i] == '\'' {
		start := i
		var ok bool
		if i, ok = findStringEnd(r, i, end); !ok {
			text := string(r[start:])
			return "", "", tokenNone, p.fault(text, ErrMacroMissingClosingQuote, "`"+text+"': missing closing quote for macro")
		}
		return seq, unescapeRunes(r, start+1, i-1), tokenBindMacro, nil
	}
	return seq, string(r[i:findEnd(r, i, end)]), tokenBind, nil
}

// ifTest returns the rest of the line after $if, without a trailing comment.
func ifTest(r []rune, i, end int) string {
	i = findEnd(r, i, end)
	s := string(r[findNonSpace(r, i, end):end])
	if j := strings.Index(s, "#"); j != -1 {
		s = s[:j]
	}
	return strings.TrimSpace(s)
}

// readSymbols reads the next two symbols. When allowStrings is true and the
// second symbol starts with a quote, the quotes are removed and the text
// between them is returned as written.
func (p *Parser) readSymbols(r []rune, i, end int, tok token, allowStrings bool) (string, string, token, error) {
	start := findNonSpace(r, i, end)
	i = findEnd(r, start, end)
	a := string(r[start:i])
	start = findNonSpace(r, i, end)
	if c := grab(r, start, end); allowStrings && c == '"' {
		// as in readline, only a double quote ends a value. A single quote is
		// part of the value, except for isearch-terminators, which doSet reads
		if pos, ok := findStringEnd(r, start, end); ok {
			return a, string(r[start+1 : pos-1]), tokenSetQuoted, nil
		}
		// a quote with no end starts the value
		return a, strings.TrimRightFunc(string(r[start+1:end]), unicode.IsSpace), tokenSetQuoted, nil
	} else if !allowStrings && (c == '"' || c == '\'') {
		// a construct keeps its quoted text whole, such as an $include name
		if pos, ok := findStringEnd(r, start, end); ok {
			return a, string(r[start:pos]), tok, nil
		}
	}
	if allowStrings {
		// the value of a set is the rest of the line, and doSet reads the
		// first word of it for a variable that is not a string
		return a, strings.TrimRightFunc(string(r[start:end]), unicode.IsSpace), tok, nil
	}
	return a, string(r[start:findEnd(r, start, end)]), tok, nil
}

// doBind handles a bind.
func (p *Parser) doBind(h Handler, sequence, action string, macro bool) error {
	if !p.conds[len(p.conds)-1] {
		return nil
	}
	p.locate(h)
	return h.Bind(p.keymap, sequence, action, macro)
}

// doSet handles a set. The quoted flag is true when the value started with a
// double quote.
func (p *Parser) doSet(h Handler, name, value string, quoted bool) error {
	if !p.conds[len(p.conds)-1] {
		return nil
	}
	// as in readline, a string variable takes the rest of the line, and any
	// other variable takes the first word
	switch {
	case name == "isearch-terminators" && strings.HasPrefix(value, "'"):
		// readline reads a quoted value here, with either quote
		value = value[1:]
		if i := strings.IndexByte(value, '\''); i != -1 {
			value = value[:i]
		}
	case name == "isearch-terminators" || name == "keymap" || name == "editing-mode" || !p.isString(h, name):
		// readline goes by the name for isearch-terminators, whatever type
		// the handler holds for it
		value = firstWord(value)
	}
	if quoted && p.isBool(h, name) {
		// readline compares the text with the quotes in it, so a quoted bool
		// is off
		p.locate(h)
		return h.Set(name, false)
	}
	switch name {
	case "keymap":
		// see: man readline
		// see: https://unix.stackexchange.com/questions/303479/what-are-readlines-modes-keymaps-and-their-default-bindings
		switch value {
		case "emacs", "emacs-standard", "emacs-meta", "emacs-ctlx",
			"vi", "vi-move", "vi-command", "vi-insert":
		default:
			return p.fault(value, ErrInvalidKeymap, "keymap: could not set value to `"+value+"'")
		}
		p.keymap = value
		return nil
	case "bell-style", "prefer-visible-bell":
		return p.doBell(h, name, value)
	case "editing-mode":
		switch value {
		case "emacs", "vi":
		default:
			return p.fault(value, ErrInvalidEditingMode, "editing-mode: could not set value to `"+value+"'")
		}
		p.locate(h)
		// as in readline, the editing mode also picks the keymap that the
		// bindings after it go to
		// and it is the mode that a later $if mode= tests
		p.mode = value
		p.keymap = "emacs"
		if value == "vi" {
			p.keymap = "vi-insert"
		}
		return h.Set(name, value)
	case "comment-begin":
		if value == "" {
			return p.fault(name, ErrInvalidValue, "comment-begin: could not set value to `'")
		}
	}
	p.locate(h)
	known := h.Get(name) != nil || knownVariable(name)
	if err := p.setVar(h, name, value); err != nil {
		return err
	}
	if !known {
		// as in readline, but the value is still passed to h, so that a
		// consumer with variables of its own can read it
		return p.fault(name, ErrUnknownVariable, name+": unknown variable name")
	}
	return nil
}

// isBool returns true when the variable name holds a bool.
func (p *Parser) isBool(h Handler, name string) bool {
	v := h.Get(name)
	if v == nil {
		v = DefaultVars()[name]
	}
	_, ok := v.(bool)
	return ok
}

// isString returns true when the variable name holds a string.
func (p *Parser) isString(h Handler, name string) bool {
	v := h.Get(name)
	if v == nil {
		v = DefaultVars()[name]
	}
	_, ok := v.(string)
	return ok
}

// firstWord returns the text of s up to the first space.
func firstWord(s string) string {
	if i := strings.IndexFunc(s, unicode.IsSpace); i != -1 {
		return s[:i]
	}
	return s
}

// atoi reads the leading number of s, as atoi in C does on a 64 bit system. It
// returns 0 when s does not start with a number. A number that does not fit in
// 64 bits becomes the largest or the smallest one, and the result is the low 32
// bits of that value, so that 2147483648 is -2147483648 and 99999999999999999999
// is -1.
func atoi(s string) int {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	end := 0
	if end < len(s) && (s[end] == '+' || s[end] == '-') {
		end++
	}
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	// ParseInt returns the largest or the smallest value for a number that is
	// out of range, as strtol does
	i, _ := strconv.ParseInt(s[:end], 10, 64)
	// keep the low 32 bits, as a C int
	i &= 0xffffffff
	if i >= 1<<31 {
		i -= 1 << 32
	}
	return int(i)
}

// emptyNumber returns the number that readline sets to the variable name when
// the value is empty. It is not always 0, and it is not always the default.
func emptyNumber(name string) int {
	switch name {
	case "completion-display-width":
		return -1
	case "completion-query-items":
		return 100
	case "history-size":
		return 500
	}
	return 0
}

// clampVar limits the number n that is set to the variable name, as readline
// does.
func clampVar(name string, n int) int {
	switch {
	case name == "history-size" && n < 0:
		return -1
	case n < 0 && (name == "keyseq-timeout" || name == "completion-query-items" || name == "completion-prefix-display-length"):
		return 0
	}
	return n
}

// knownVariable returns true when readline has a variable with name.
func knownVariable(name string) bool {
	if _, ok := DefaultVars()[name]; ok {
		return true
	}
	// readline has no default for these
	return name == "isearch-terminators" || name == "keymap"
}

// setVar passes the value of a set to h, as the type that h holds for name.
func (p *Parser) setVar(h Handler, name, value string) error {
	if name == "isearch-terminators" {
		// always text, so that a value such as 1 is not read as a number
		return h.Set(name, value)
	}
	if v := h.Get(name); v != nil {
		// defined in vars, so pass to set only as that type
		var z any
		switch v.(type) {
		case bool:
			// as in readline, a bool with no value is on
			v := strings.ToLower(value)
			z = v == "" || v == "on" || v == "1"
		case string:
			z = value
		case int:
			if value == "" {
				z = emptyNumber(name)
			} else {
				z = clampVar(name, atoi(value))
			}
		default:
			panic(fmt.Sprintf("unsupported type %T", v))
		}
		return h.Set(name, z)
	}
	// not set, so try to convert to usable value
	if i, err := strconv.Atoi(value); err == nil {
		return h.Set(name, i)
	}
	switch strings.ToLower(value) {
	case "off":
		return h.Set(name, false)
	case "on":
		return h.Set(name, true)
	}
	return h.Set(name, value)
}

// doBell handles a set of bell-style or prefer-visible-bell. As in readline,
// the two variables share one setting, the bell style, so the last one set
// wins. A set of prefer-visible-bell also keeps its own value.
func (p *Parser) doBell(h Handler, name, value string) error {
	style := "audible"
	if name == "bell-style" {
		switch strings.ToLower(value) {
		case "", "audible", "on":
		case "none", "off":
			style = "none"
		case "visible":
			style = "visible"
		default:
			// readline leaves the style as it was
			return p.fault(value, ErrInvalidValue, "bell-style: could not set value to `"+value+"'")
		}
	} else if v := strings.ToLower(value); v == "" || v == "on" || v == "1" {
		style = "visible"
	}
	p.locate(h)
	if err := h.Set("bell-style", style); err != nil {
		return err
	}
	if name == "prefer-visible-bell" {
		return h.Set(name, style == "visible")
	}
	return nil
}

// test evaluates the test of an $if.
func (p *Parser) test(h Handler, b string) bool {
	switch {
	case strings.HasPrefix(b, "mode="):
		return strings.TrimPrefix(b, "mode=") == p.mode
	case strings.HasPrefix(b, "term="):
		return termMatches(strings.TrimPrefix(b, "term="), p.term)
	}
	name, op, value, ok := splitTest(b)
	switch {
	case !ok:
		return strings.EqualFold(b, p.app)
	case name == "version":
		return compareVersions(p.version, value, op)
	case name == "term":
		eq := termMatches(value, p.term)
		return eq == (op != "!=")
	case name == "mode":
		return (value == p.mode) == (op != "!=")
	}
	// $if variable == value, which readline has had since 8.1
	var v any
	if h != nil {
		v = h.Get(name)
	}
	if v == nil {
		return false
	}
	var s string
	switch x := v.(type) {
	case bool:
		s = "off"
		if x {
			s = "on"
		}
	default:
		s = fmt.Sprint(x)
	}
	eq := strings.EqualFold(s, value)
	switch op {
	case "=", "==":
		return eq
	case "!=":
		return !eq
	}
	return false
}

// termMatches returns true when the term test t names the terminal term. As
// readline does, it compares the whole name and the part before the first
// dash.
func termMatches(t, term string) bool {
	if strings.EqualFold(t, term) {
		return true
	}
	name, _, _ := strings.Cut(term, "-")
	return strings.EqualFold(t, name)
}

// splitTest splits an $if test of the form "name op value", where the spaces
// around op are optional. It returns false when b has no operator.
func splitTest(b string) (string, string, string, bool) {
	i := strings.IndexAny(b, "=!<>")
	if i <= 0 {
		return "", "", "", false
	}
	j := i + 1
	if j < len(b) && b[j] == '=' {
		j++
	}
	op := b[i:j]
	switch op {
	case "=", "==", "!=", "<", "<=", ">", ">=":
	default:
		return "", "", "", false
	}
	name, value := strings.TrimSpace(b[:i]), strings.TrimSpace(b[j:])
	if name == "" || value == "" {
		return "", "", "", false
	}
	return name, op, value, true
}

// compareVersions compares the readline version a to b with op. A version is
// a major number with an optional minor number, such as 8 or 8.3.
func compareVersions(a, b, op string) bool {
	am, an := parseVersion(a)
	bm, bn := parseVersion(b)
	c := am - bm
	if c == 0 {
		c = an - bn
	}
	switch op {
	case "=", "==":
		return c == 0
	case "!=":
		return c != 0
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	case ">=":
		return c >= 0
	}
	return false
}

// parseVersion parses a version of the form major or major.minor.
func parseVersion(s string) (int, int) {
	maj, minor, _ := strings.Cut(s, ".")
	m, _ := strconv.Atoi(maj)
	n, _ := strconv.Atoi(minor)
	return m, n
}

// do handles a construct.
func (p *Parser) do(h Handler, a, b string) error {
	switch a {
	case "$if":
		p.conds = append(p.conds, p.test(h, b))
		return nil
	case "$else":
		if len(p.conds) == 1 {
			return p.fault("$else", ErrElseWithoutMatchingIf, "$else found without matching $if")
		}
		p.conds[len(p.conds)-1] = !p.conds[len(p.conds)-1]
		return nil
	case "$endif":
		if len(p.conds) == 1 {
			return p.fault("$endif", ErrEndifWithoutMatchingIf, "$endif without matching $if")
		}
		p.conds = p.conds[:len(p.conds)-1]
		return nil
	case "$include":
		if !p.conds[len(p.conds)-1] {
			return nil
		}
		buf, err := h.ReadFile(b)
		if err != nil {
			// readline says nothing when it cannot read the file
			return nil //nolint:nilerr
		}
		if p.depth >= maxIncludeDepth {
			return p.fault("$include "+b, ErrIncludeTooDeep, "")
		}
		// the included file has a parser of its own, and its errors are
		// recorded here with its own name and line
		child := New(WithName(b), WithApp(p.app), WithTerm(p.term), WithMode(p.mode), WithVersion(p.version), WithHaltOnErr(p.haltOnErr))
		child.depth = p.depth + 1
		if err = child.Parse(bytes.NewReader(buf), h); err != nil {
			var es errs
			if errors.As(err, &es) {
				p.errs = append(p.errs, es...)
			} else {
				p.errs = append(p.errs, err)
			}
			if p.haltOnErr {
				return &includeError{}
			}
		}
		return nil
	}
	if !p.conds[len(p.conds)-1] {
		return nil
	}
	// delegate unknown construct
	p.locate(h)
	if err := h.Do(a, b); err != nil {
		var msg string
		if errors.Is(err, ErrUnknownDirective) {
			msg = strings.TrimPrefix(a, "$") + ": unknown parser directive"
		}
		return p.fault(a+" "+b, err, msg)
	}
	return nil
}

// Option is a parser option.
type Option func(*Parser)

// WithHaltOnErr is a parser option to halt on every encountered error.
func WithHaltOnErr(haltOnErr bool) Option {
	return func(p *Parser) {
		p.haltOnErr = haltOnErr
	}
}

// WithStrict is a parser option that is kept for compatibility. The parser
// always rejects a keymap that readline does not have.
func WithStrict(strict bool) Option {
	return func(p *Parser) {
		p.strict = strict
	}
}

// WithName is a parser option to set the file name.
func WithName(name string) Option {
	return func(p *Parser) {
		p.name = name
	}
}

// WithApp is a parser option to set the app name.
func WithApp(app string) Option {
	return func(p *Parser) {
		p.app = app
	}
}

// WithVersion is a parser option to set the readline version that $if version
// tests compare against. The default is DefaultVersion.
func WithVersion(version string) Option {
	return func(p *Parser) {
		p.version = version
	}
}

// WithTerm is a parser option to set the term name.
func WithTerm(term string) Option {
	return func(p *Parser) {
		p.term = term
	}
}

// WithMode is a parser option to set the mode name.
func WithMode(mode string) Option {
	return func(p *Parser) {
		p.mode = mode
	}
}

// ParseError is a parse error.
type ParseError struct {
	Name string
	Line int
	Text string
	Err  error

	// Msg is the wording that readline uses for the fault, such as "foo:
	// unknown parser directive". It is empty when readline has no wording
	// for the fault.
	Msg string
}

// Message returns Msg, or the text of Err when Msg is empty.
func (err *ParseError) Message() string {
	if err.Msg != "" {
		return err.Msg
	}
	return err.Err.Error()
}

// Error satisfies the error interface.
func (err *ParseError) Error() string {
	var s string
	if err.Name != "" {
		s = " " + err.Name + ":"
	}
	return fmt.Sprintf("inputrc:%s line %d: %s: %v", s, err.Line, err.Text, err.Err)
}

// Unwrap satisfies the errors.Unwrap call.
func (err *ParseError) Unwrap() error {
	return err.Err
}

// token is a inputrc line token.
type token int

// inputrc line tokens.
const (
	tokenNone token = iota
	tokenBind
	tokenBindMacro
	tokenSet
	tokenSetQuoted
	tokenConstruct
)

// String satisfies the fmt.Stringer interface.
func (tok token) String() string {
	switch tok {
	case tokenNone:
		return "none"
	case tokenBind:
		return "bind"
	case tokenBindMacro:
		return "bind-macro"
	case tokenSet, tokenSetQuoted:
		return "set"
	case tokenConstruct:
		return "construct"
	}
	return fmt.Sprintf("token(%d)", tok)
}

// findNonSpace finds first non space rune in r, returning end if not found.
func findNonSpace(r []rune, i, end int) int {
	for ; i < end && unicode.IsSpace(r[i]); i++ {
	}
	return i
}

// findEnd finds end of the current symbol (position of next #, space, or line
// end), returning end if not found.
func findEnd(r []rune, i, end int) int {
	for ; i < end && r[i] != '#' && !unicode.IsSpace(r[i]) && !unicode.IsControl(r[i]); i++ {
	}
	return i
}

// findStringEnd finds end of the string, returning end if not found.
func findStringEnd(r []rune, i, end int) (int, bool) {
	quote := r[i]
	for i++; i < end; i++ {
		switch r[i] {
		case '\\':
			i++
		case quote:
			return i + 1, true
		}
	}
	return i, false
}

// grab returns r[i] when i < end, 0 otherwise.
func grab(r []rune, i, end int) rune {
	if i < end {
		return r[i]
	}
	return 0
}

// decodeKey decodes named key sequence.
func decodeKey(r []rune, i, end int) (string, error) {
	// seek end of sequence
	start := i
	for ; i < end && r[i] != ':' && r[i] != '#' && !unicode.IsSpace(r[i]) && !unicode.IsControl(r[i]); i++ {
	}
	s := strings.ToLower(string(r[start:i]))
	meta, control := false, false
	for i := strings.Index(s, "-"); i != -1; i = strings.Index(s, "-") {
		switch strings.TrimPrefix(s[:i], `\`) {
		case "control", "ctrl", "c":
			control = true
		case "meta", "m":
			meta = true
		default:
			return "", ErrUnknownModifier
		}
		s = s[i+1:]
	}
	var c rune
	switch s {
	case "":
		return "", nil
	case "delete", "del", "rubout":
		c = Delete
	case "escape", "esc":
		c = Esc
	case "newline", "linefeed", "lfd":
		c = Newline
	case "return", "ret":
		c = Return
	case "tab":
		c = Tab
	case "space", "spc":
		c = Space
	case "formfeed", "ffd":
		c = Formfeed
	case "vertical", "vrt":
		c = Vertical
	default:
		c, _ = utf8.DecodeRuneInString(s)
	}
	switch {
	case control && meta:
		return string([]rune{Esc, Encontrol(c)}), nil
	case control:
		c = Encontrol(c)
	case meta:
		return string([]rune{Esc, c}), nil
	}
	return string(c), nil
}

// unescapeRunes decodes escaped string sequence.
func unescapeRunes(r []rune, i, end int) string {
	if end-i <= 1 {
		return string(r[i:end])
	}
	// the result is bytes, because readline reads a key sequence as bytes and
	// \377 or \xff is one byte, not the UTF-8 encoding of U+00FF
	var s []byte
	put := func(c ...rune) {
		for _, r := range c {
			s = utf8.AppendRune(s, r)
		}
	}
	var c0, c1, c2, c3, c4, c5 rune
	for ; i < end; i++ {
		if c0 = r[i]; c0 == '\\' {
			c1, c2, c3, c4, c5 = grab(r, i+1, end), grab(r, i+2, end), grab(r, i+3, end), grab(r, i+4, end), grab(r, i+5, end)
			switch {
			case c1 == 'a': // \a alert (bell)
				put(Alert)
				i++
			case c1 == 'b': // \b backspace
				put(Backspace)
				i++
			case c1 == 'd': // \d delete
				put(Delete)
				i++
			case c1 == 'e': // \e escape
				put(Esc)
				i++
			case c1 == 'f': // \f form feed
				put(Formfeed)
				i++
			case c1 == 'n': // \n new line
				put(Newline)
				i++
			case c1 == 'r': // \r carriage return
				put(Return)
				i++
			case c1 == 't': // \t tab
				put(Tab)
				i++
			case c1 == 'v': // \v vertical
				put(Vertical)
				i++
			case c1 == '\\', c1 == '"', c1 == '\'': // \\ \" \' literal
				put(c1)
				i++
			case c1 == 'x' && hexDigit(c2) && hexDigit(c3): // \xHH hex
				s = append(s, byte((hexVal(c2)<<4|hexVal(c3))&0xff))
				i += 3
			case c1 == 'x' && hexDigit(c2): // \xH hex
				s = append(s, byte(hexVal(c2)&0xff))
				i += 2
			case octDigit(c1) && octDigit(c2) && octDigit(c3): // \nnn octal
				s = append(s, byte(((c1-'0')<<6|(c2-'0')<<3|(c3-'0'))&0xff))
				i += 3
			case octDigit(c1) && octDigit(c2): // \nn octal
				s = append(s, byte(((c1-'0')<<3|(c2-'0'))&0xff))
				i += 2
			case octDigit(c1): // \n octal
				s = append(s, byte((c1-'0')&0xff))
				i++
			case ((c1 == 'C' && c4 == 'M') || (c1 == 'M' && c4 == 'C')) && c2 == '-' && c3 == '\\' && c5 == '-':
				// \C-\M- or \M-\C- control meta prefix
				if c6 := grab(r, i+6, end); c6 != 0 {
					put(Esc, Encontrol(c6))
					i += 6
				} else {
					i += 5
				}
			case c1 == 'C' && c2 == '-' && c3 == '?': // \C-? control + ?
				put(Delete)
				i += 3
			case c1 == 'C' && c2 == '-' && c3 == '\\' && c4 == '\\': // \C-\\ control backslash
				put(Encontrol('\\'))
				i += 4
			case c1 == 'C' && c2 == '-': // \C- control prefix
				put(Encontrol(c3))
				i += 3
			case c1 == 'M' && c2 == '-' && c3 == 0: // \M- isolated meta
				put(Esc)
				i += 2
			case c1 == 'M' && c2 == '-': // \M- meta prefix, as Esc then the key
				put(Esc, c3)
				i += 3
			default:
				put(c1)
				i++
			}
			continue
		}
		put(c0)
	}
	return string(s)
}

// octDigit returns true when r is 0-7.
func octDigit(r rune) bool {
	return '0' <= r && r <= '7'
}

// hexDigit returns true when r is 0-9A-Fa-f.
func hexDigit(r rune) bool {
	return '0' <= r && r <= '9' || 'A' <= r && r <= 'F' || 'a' <= r && r <= 'f'
}

// hexVal converts a rune to its hex value.
func hexVal(r rune) rune {
	switch {
	case 'a' <= r && r <= 'f':
		return r - 'a' + 10
	case 'A' <= r && r <= 'F':
		return r - 'A' + 10
	}
	return r - '0'
}
