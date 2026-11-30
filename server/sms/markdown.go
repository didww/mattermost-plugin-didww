package sms

import (
	"regexp"
	"strings"
	"unicode"
)

// zeroWidthSpace is invisible, and unlike a space it doesn't count as whitespace in markdown.
const zeroWidthSpace = "\u200b"

// urlStart finds where a web address begins inside a word.
var urlStart = regexp.MustCompile(`(?i)https?://|www\.`)

// EscapeMarkdown makes text from outside Mattermost display as it was written. Without it
// the sender of an SMS could post an image that loads from their own server, a link whose
// text hides its target, or a line dressed up as another message. Web addresses stay as they
// are, so they remain clickable and show where they lead.
//
// The text is meant to follow other text on the first line of a post, as in "**+123:** text":
// only its later lines are guarded against starting a heading, quote, list or code block.
func EscapeMarkdown(text string) string {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		escaped := escapeLine(line)
		if i > 0 && startsBlock(line) {
			escaped = zeroWidthSpace + escaped
		}
		lines[i] = escaped
	}
	return strings.Join(lines, "\n")
}

// startsBlock reports whether a line could open a markdown block: every block marker, and
// the indentation of a code block, is something other than a letter.
func startsBlock(line string) bool {
	for _, r := range line {
		return !unicode.IsLetter(r) && strings.TrimSpace(line) != ""
	}
	return false
}

func escapeLine(line string) string {
	var b strings.Builder
	for line != "" {
		end := strings.IndexFunc(line, unicode.IsSpace)
		if end < 0 {
			end = len(line)
		}
		escapeWord(&b, line[:end])
		line = line[end:]

		space := strings.IndexFunc(line, func(r rune) bool { return !unicode.IsSpace(r) })
		if space < 0 {
			space = len(line)
		}
		b.WriteString(line[:space])
		line = line[space:]
	}
	return b.String()
}

// escapeWord escapes a run of non-space characters, except for a web address in it: the
// renderer takes a backslash inside an address as part of the link, which would break it.
// The address ends where it could close and let markdown begin again.
func escapeWord(b *strings.Builder, word string) {
	loc := urlStart.FindStringIndex(word)
	if loc == nil {
		escapeText(b, word)
		return
	}
	before, address := word[:loc[0]], word[loc[0]:]
	end := len(address)
	if i := strings.IndexAny(address, "`[]|"); i >= 0 {
		end = i
	}
	// The renderer drops this punctuation from the end of an address and reads it as text.
	end = len(strings.TrimRight(address[:end], `?!.,:*_~'"`))

	escapeText(b, before)
	b.WriteString(address[:end])
	escapeText(b, address[end:])
}

// escapeText puts a backslash before the characters that format text or build links, images
// and tables. All of them are ASCII, so the string is walked byte by byte.
func escapeText(b *strings.Builder, s string) {
	for i := range len(s) {
		c := s[i]
		switch c {
		case '\\':
			// Before a letter or digit a backslash is shown as it is, and a doubled one
			// would be shown twice. Anywhere else it would escape what follows it.
			if i+1 < len(s) && isASCIIAlphanumeric(s[i+1]) {
				b.WriteByte(c)
			} else {
				b.WriteString(`\\`)
			}
		case '`', '*', '_', '~', '[', ']', '|':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
}

func isASCIIAlphanumeric(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
