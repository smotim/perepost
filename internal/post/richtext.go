package post

import (
	"slices"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"
)

// Entity is markup in the Telegram form: the richer of the two platforms.
type Entity = models.MessageEntity

// RichText is text with its markup. Both platforms count offsets in UTF-16
// code units, so the text is stored in them too.
type RichText struct {
	Units    []uint16
	Entities []Entity
}

func NewRichText(text string, entities []Entity) RichText {
	return RichText{Units: utf16.Encode([]rune(text)), Entities: entities}
}

// LinkText is a line that is a link.
func LinkText(label, url string) RichText {
	t := NewRichText(label, nil)
	t.Entities = []Entity{{Type: models.MessageEntityTypeTextLink, Length: len(t.Units), URL: url}}

	return t
}

// Clone returns a copy that can be appended to without changing the original.
func (t RichText) Clone() RichText {
	return RichText{Units: slices.Clone(t.Units), Entities: slices.Clone(t.Entities)}
}

// Append adds text after a blank line, shifting its entities.
func (t *RichText) Append(other RichText) {
	if len(other.Units) == 0 {
		return
	}
	if len(t.Units) > 0 {
		t.Units = append(t.Units, '\n', '\n')
	}
	shift := len(t.Units)
	for _, e := range other.Entities {
		e.Offset += shift
		t.Entities = append(t.Entities, e)
	}
	t.Units = append(t.Units, other.Units...)
}

// LowSurrogate reports the second half of a character outside the BMP.
func LowSurrogate(unit uint16) bool { return unit >= 0xDC00 && unit <= 0xDFFF }

func isSpace(u uint16) bool {
	return u == ' ' || u == '\n' || u == '\t' || u == '\r'
}

func SkipSpace(units []uint16, i int) int {
	for i < len(units) && isSpace(units[i]) {
		i++
	}

	return i
}

func TrimRight(units []uint16, i int) int {
	for i > 0 && isSpace(units[i-1]) {
		i--
	}

	return i
}
