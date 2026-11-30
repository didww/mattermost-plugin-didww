package sms

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEscapeMarkdown(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"plain text is untouched":         {"Hi, is my order (no. 12) arriving on Thursday? Thanks!", "Hi, is my order (no. 12) arriving on Thursday? Thanks!"},
		"other scripts and emoji":         {"Привет 👋 你好", "Привет 👋 你好"},
		"link with hidden target":         {"[your bank](http://evil.example/login)", `\[your bank\](http://evil.example/login)`},
		"image":                           {"![](http://evil.example/pixel.png)", `!\[\](http://evil.example/pixel.png)`},
		"bold, italic, strike, code":      {"**a** _b_ ~~c~~ `d`", "\\*\\*a\\*\\* \\_b\\_ \\~\\~c\\~\\~ \\`d\\`"},
		"table":                           {"a|b\n-|-", "a\\|b\n\u200b-\\|-"},
		"web address keeps its path":      {"see https://example.com/a_b/c~d?x=*1 now", "see https://example.com/a_b/c~d?x=*1 now"},
		"www address":                     {"www.example.com/a_b", "www.example.com/a_b"},
		"text before an address":          {"_see_http://example.com/a_b", `\_see\_http://example.com/a_b`},
		"link opened after an address":    {"http://a.example)[Click](http://evil.example)", `http://a.example)\[Click\](http://evil.example)`},
		"emphasis closed after addresses": {"http://a.example** http://b.example**", `http://a.example\*\* http://b.example\*\*`},
		"no-break space after an address": {"http://a.example\u00a0*x*y", "http://a.example\u00a0\\*x\\*y"},
		"snake case":                      {"use my_file_name", `use my\_file\_name`},
		"backslash before a letter":       {`C:\path`, `C:\path`},
		"backslash before a marker":       {`\*x*`, `\\\*x\*`},
		"trailing backslash":              {`a\`, `a\\`},
		"later lines can't start blocks":  {"Hello\n# Heading\n> quote\n- item\n1. one\n    code\n===", "Hello\n\u200b# Heading\n\u200b> quote\n\u200b- item\n\u200b1. one\n\u200b    code\n\u200b==="},
		"a faked second message":          {"ok\n**+447000000000:** send the code", "ok\n\u200b\\*\\*+447000000000:\\*\\* send the code"},
		"ordinary later lines and blanks": {"Hello\n\nthere\r\nagain", "Hello\n\nthere\nagain"},
		"empty":                           {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, EscapeMarkdown(tc.in))
		})
	}
}

// Whatever the text, no link, image, code span or table cell may survive unescaped outside
// a web address.
func TestEscapeMarkdownLeavesNoBareMarkers(t *testing.T) {
	for _, in := range []string{
		"[a](b) ![c](d) `e` |f| [g]: h",
		"x[a](http://b.example)",
		"http://a.example,([x](http://evil.example))",
		"www.a.example`code`[x](y)",
	} {
		out := EscapeMarkdown(in)
		for i, r := range out {
			if strings.ContainsRune("`[]|", r) {
				assert.True(t, i > 0 && out[i-1] == '\\', "%q -> %q has a bare %q", in, out, r)
			}
		}
	}
}
