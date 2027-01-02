package assets

import (
	"bytes"
	"io"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
)

// openerOf is the opening bracket each closing one ends.
var openerOf = map[byte]byte{'}': '{', ']': '[', ')': '('}

// checkCSS returns the first syntax error in src, with its line: a bracket,
// comment or string not closed, or a closing bracket that ends nothing. The
// CSS minifier copies a broken rule through instead of failing, and its
// parser closes at the end of the file whatever is still open, so a mistake
// like these would swallow the rules after it unnoticed. Rules are not
// parsed: tdewolff's parser rejects valid nesting such as
// .a{@media (x){color:red}}, and a browser skips a broken declaration anyway.
func checkCSS(src []byte) error {
	in := parse.NewInputBytes(src) // writes a 0 past len(src) until Restore
	defer in.Restore()
	l := css.NewLexer(in)
	at := func(off int, msg string, a ...any) error { // the line of off, not of the lexer
		return parse.NewError(bytes.NewReader(src), off, msg, a...)
	}
	type bracket struct {
		c   byte
		off int
	}
	var open []bracket // innermost last
	for {
		tt, data := l.Next()
		start := in.Offset() - len(data)
		switch tt {
		case css.ErrorToken:
			if err := l.Err(); err != io.EOF {
				return err
			}
			if len(open) > 0 {
				b := open[len(open)-1]
				return at(b.off, "%q not closed", string(b.c))
			}
			return nil
		case css.BadStringToken:
			return at(start, "string not closed on its line")
		case css.BadURLToken:
			return at(start, "bad url()")
		case css.URLToken:
			if !closedURL(data) {
				return at(start, "url( not closed")
			}
		case css.StringToken:
			if !closedString(data) {
				return at(start, "string not closed")
			}
		case css.CommentToken:
			if len(data) < 4 || string(data[len(data)-2:]) != "*/" {
				return at(start, "comment not closed")
			}
		case css.LeftBraceToken, css.LeftBracketToken, css.LeftParenthesisToken:
			open = append(open, bracket{data[0], start})
		case css.FunctionToken: // rgb(
			open = append(open, bracket{'(', start + len(data) - 1})
		case css.RightBraceToken, css.RightBracketToken, css.RightParenthesisToken:
			if len(open) == 0 || open[len(open)-1].c != openerOf[data[0]] {
				return at(start, "unexpected %q", data)
			}
			open = open[:len(open)-1]
		}
	}
}

// closedString reports whether a string token ends with its own quote, not an
// escaped one: the lexer ends a string at the end of the file too.
func closedString(s []byte) bool {
	return len(s) >= 2 && s[len(s)-1] == s[0] && !escaped(s)
}

// closedURL reports whether a url( token ends with its own ), not an escaped
// one or one inside a string not closed: the lexer ends it at the end of the
// file too.
func closedURL(s []byte) bool {
	if s[len(s)-1] != ')' || escaped(s) {
		return false
	}
	arg := bytes.TrimSpace(s[bytes.IndexByte(s, '(')+1 : len(s)-1])
	return len(arg) == 0 || arg[0] != '"' && arg[0] != '\'' || closedString(arg)
}

// escaped reports whether the last byte of s follows an odd number of
// backslashes.
func escaped(s []byte) bool {
	n := 0
	for i := len(s) - 2; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}
