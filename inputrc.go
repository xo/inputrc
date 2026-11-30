// Package inputrc parses readline inputrc files.
package inputrc

//go:generate go run gen.go

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DefaultVersion is the readline version that an $if version test compares
// against, when the caller does not set one with WithVersion.
const DefaultVersion = "8.3"

// Parse parses inputrc data from r.
func Parse(r io.Reader, h Handler, opts ...Option) error {
	return New(opts...).Parse(r, h)
}

// ParseBytes parses inputrc data from buf.
//
// As readline does, the parser reports a line with a fault and goes on with the
// next line, so every good line reaches the handler. If any line had a fault,
// ParseBytes returns the faults as one error, and each fault in it is a
// *ParseError. To read them one by one, assert that the error has an
// Unwrap() []error method, as with the error that errors.Join returns. To look
// for one fault, use errors.Is or errors.As. If the WithHaltOnErr option is
// set, the parse stops at the first fault. The same holds for ParseFile and
// UserDefault.
func ParseBytes(buf []byte, h Handler, opts ...Option) error {
	return New(opts...).Parse(bytes.NewReader(buf), h)
}

// ParseFile parses inputrc data from a file name.
func ParseFile(name string, h Handler, opts ...Option) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return New(append(opts, WithName(name))...).Parse(f, h)
}

// UserDefault loads default inputrc settings for the user, as readline does.
//
// If the INPUTRC environment variable is not empty, UserDefault reads that
// file and no other. If the file does not exist, UserDefault loads nothing and
// returns no error, and it does not fall back to another file. If INPUTRC is
// empty or unset, UserDefault reads the first file that exists of ~/.inputrc
// (_inputrc on Windows) and /etc/inputrc.
func UserDefault(u *user.User, cfg *Config, opts ...Option) error {
	if name := os.Getenv("INPUTRC"); name != "" {
		buf, err := cfg.ReadFile(name)
		switch {
		case err != nil && errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return err
		}
		return ParseBytes(buf, cfg, append(opts, WithName(name))...)
	}
	// build possible file list
	var files []string
	if u != nil {
		name := ".inputrc"
		if runtime.GOOS == "windows" {
			name = "_inputrc"
		}
		files = append(files, filepath.Join(u.HomeDir, name))
	}
	if runtime.GOOS != "windows" {
		files = append(files, "/etc/inputrc")
	}
	// load first available file
	for _, name := range files {
		buf, err := cfg.ReadFile(name)
		switch {
		case err != nil && errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return err
		}
		return ParseBytes(buf, cfg, append(opts, WithName(name))...)
	}
	return nil
}

// Unescape unescapes a inputrc string.
func Unescape(s string) string {
	r := []rune(s)
	return unescapeRunes(r, 0, len(r))
}

// Escape escapes a inputrc string.
func Escape(s string) string {
	return escape(s, map[rune]string{
		Delete: `\C-?`,
		Return: `\C-M`,
	})
}

// EscapeMacro escapes a inputrc macro.
func EscapeMacro(s string) string {
	return escape(s, map[rune]string{
		Delete: `\d`,
		Return: `\r`,
	})
}

// escape escapes s using m.
func escape(s string, m map[rune]string) string {
	var v []string
	for i := 0; i < len(s); {
		c, n := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && n == 1 {
			// a byte that is not UTF-8, which \xHH reads back as that byte
			v = append(v, fmt.Sprintf(`\x%02x`, s[i]))
			i++
			continue
		}
		i += n
		switch c {
		case Alert:
			v = append(v, `\a`)
		case Backspace:
			v = append(v, `\b`)
		case Delete:
			v = append(v, m[Delete]) // \C-? or \d
		case Esc:
			v = append(v, `\e`)
		case Formfeed:
			v = append(v, `\f`)
		case Newline:
			v = append(v, `\n`)
		case Return:
			v = append(v, m[Return]) // \C-M or \r
		case Tab:
			v = append(v, `\t`)
		case Vertical:
			v = append(v, `\v`)
		case '\\', '"', '\'':
			v = append(v, `\`+string(c))
		default:
			var s string
			if IsControl(c) {
				s += `\C-`
				c = Decontrol(c)
			}
			switch {
			case unicode.IsPrint(c):
				s += string(c)
			case c < utf8.RuneSelf:
				s += fmt.Sprintf(`\x%02x`, c)
			default:
				// \xHH is one byte, so write each byte of the UTF-8 encoding
				var sb strings.Builder
				for _, b := range []byte(string(c)) {
					fmt.Fprintf(&sb, `\x%02x`, b)
				}
				s += sb.String()
			}
			v = append(v, s)
		}
	}
	return strings.Join(v, "")
}

// Encontrol encodes a Control-c code.
func Encontrol(c rune) rune {
	return unicode.ToUpper(c) & Control
}

// Decontrol decodes a Control-c code.
func Decontrol(c rune) rune {
	return unicode.ToUpper(c | 0x40)
}

// IsControl returns true when c is a Control-c code.
func IsControl(c rune) bool {
	return c < Space && c&Meta == 0
}

// Enmeta encodes a Meta-c code.
func Enmeta(c rune) rune {
	return c | Meta
}

// Demeta decodes a Meta-c code.
func Demeta(c rune) rune {
	return c & ^Meta
}

// IsMeta returns true when c is a Meta-c code.
func IsMeta(c rune) bool {
	return c > Delete && c <= 0xff
}

// errs is a list of errors that a parse found. It satisfies the error
// interface, and errors.Is and errors.As look through the list.
type errs []error

// Error satisfies the error interface. It returns the text of each error on a
// line of its own.
func (es errs) Error() string {
	var sb strings.Builder
	for i, err := range es {
		if i != 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(err.Error())
	}
	return sb.String()
}

// Unwrap returns the errors in the list.
func (es errs) Unwrap() []error {
	return es
}

// Error is a error.
type Error string

// Errors.
const (
	// ErrBindMissingClosingQuote is the bind missing closing quote error.
	ErrBindMissingClosingQuote Error = `bind missing closing quote`
	// ErrMissingColon is the missing : error.
	ErrMissingColon Error = "missing :"
	// ErrMacroMissingClosingQuote is the macro missing closing quote error.
	ErrMacroMissingClosingQuote Error = `macro missing closing quote`
	// ErrInvalidKeymap is the invalid keymap error.
	ErrInvalidKeymap Error = "invalid keymap"
	// ErrInvalidEditingMode is the invalid editing mode error.
	ErrInvalidEditingMode Error = "invalid editing mode"
	// ErrElseWithoutMatchingIf is the $else without matching $if error.
	ErrElseWithoutMatchingIf Error = "$else without matching $if"
	// ErrEndifWithoutMatchingIf is the $endif without matching $if error.
	ErrEndifWithoutMatchingIf Error = "$endif without matching $if"
	// ErrInvalidValue is the invalid value error.
	ErrInvalidValue Error = "invalid value"
	// ErrUnknownVariable is the unknown variable error.
	ErrUnknownVariable Error = "unknown variable"
	// ErrUnknownDirective is the unknown directive error.
	ErrUnknownDirective Error = "unknown directive"
	// ErrIncludeTooDeep is the $include nesting too deep error.
	ErrIncludeTooDeep Error = "$include nesting too deep"
	// ErrUnknownModifier is the unknown modifier error.
	ErrUnknownModifier Error = "unknown modifier"
)

// Error satisfies the error interface.
func (err Error) Error() string {
	return string(err)
}

// Keys.
const (
	Control   rune = 0x1f
	Meta      rune = 0x80
	Esc       rune = 0x1b
	Delete    rune = 0x7f
	Alert     rune = '\a'
	Backspace rune = '\b'
	Formfeed  rune = '\f'
	Newline   rune = '\n'
	Return    rune = '\r'
	Tab       rune = '\t'
	Vertical  rune = '\v'
	Space     rune = ' '
	// Rubout = Delete
)
