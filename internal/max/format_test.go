package max

import (
	stdhtml "html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

func entity(t models.MessageEntityType, offset, length int) post.Entity {
	return post.Entity{Type: t, Offset: offset, Length: length}
}

func rich(text string, entities ...post.Entity) richText {
	return richText(post.NewRichText(text, entities))
}

func html(text string, entities ...post.Entity) string {
	t := rich(text, entities...)

	return t.render(0, len(t.Units))
}

func TestRenderEscapesText(t *testing.T) {
	got := html("a < b & c > d")
	if want := "a &lt; b &amp; c &gt; d"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRenderNestedEntitiesAndLinks(t *testing.T) {
	link := entity(models.MessageEntityTypeTextLink, 0, 6)
	link.URL = `https://example.com/?a=1&b="2"`
	got := html("Билеты тут",
		link,
		entity(models.MessageEntityTypeBold, 0, 10),
		entity(models.MessageEntityTypeItalic, 7, 3),
	)
	want := `<b><a href="https://example.com/?a=1&amp;b=&quot;2&quot;">Билеты</a> <i>тут</i></b>`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRenderCountsOffsetsInUTF16(t *testing.T) {
	// An emoji outside the BMP takes two UTF-16 code units
	got := html("🎉 Привет 👋", entity(models.MessageEntityTypeBold, 3, 6))
	if want := "🎉 <b>Привет</b> 👋"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRenderMapsTelegramOnlyEntities(t *testing.T) {
	got := html("цитата спойлер код",
		entity(models.MessageEntityTypeExpandableBlockquote, 0, 6),
		entity(models.MessageEntityTypeSpoiler, 7, 7),
		entity(models.MessageEntityTypePre, 15, 3),
	)
	if want := "<blockquote>цитата</blockquote> спойлер <code>код</code>"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRenderWrapsBareURLs(t *testing.T) {
	got := html("example.com/a?b&c", entity(models.MessageEntityTypeURL, 0, 17))
	if want := `<a href="https://example.com/a?b&amp;c">example.com/a?b&amp;c</a>`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, broken := range []post.Entity{
		entity(models.MessageEntityTypeURL, -1, 2), entity(models.MessageEntityTypeURL, 1, -1),
		entity(models.MessageEntityTypeURL, 5, 1), entity(models.MessageEntityTypeURL, 1, 4),
	} {
		if got := html("text", broken); got != "text" {
			t.Errorf("%d+%d: %q", broken.Offset, broken.Length, got)
		}
	}
}

func TestRenderSameRangeEntities(t *testing.T) {
	got := html("x", entity(models.MessageEntityTypeBold, 0, 1), entity(models.MessageEntityTypeItalic, 0, 1))
	if want := "<b><i>x</i></b>"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAppendShiftsEntities(t *testing.T) {
	var text post.RichText
	text.Append(post.NewRichText("первый", nil))
	text.Append(post.NewRichText("второй", []post.Entity{entity(models.MessageEntityTypeBold, 0, 6)}))
	if got, want := richText(text).render(0, len(text.Units)), "первый\n\n<b>второй</b>"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestShortTextIsOnePart(t *testing.T) {
	parts := rich("  привет\n").split(textLimit)
	if len(parts) != 1 || parts[0] != "привет" {
		t.Fatalf("got %q", parts)
	}
}

func TestSplitCutsWhereItReadsBest(t *testing.T) {
	bold := func(offset, length int) post.Entity { return entity(models.MessageEntityTypeBold, offset, length) }
	for _, tc := range []struct {
		name  string
		text  richText
		limit int
		want  []string
	}{
		{"fits exactly", rich("ab cd"), 5, []string{"ab cd"}},
		{"paragraph before a line", rich("a\n\nb\nc d"), 6, []string{"a", "b\nc d"}},
		{"line before a space", rich("a b\nc d"), 6, []string{"a b", "c d"}},
		{"the last space that fits", rich("ab cd ef"), 5, []string{"ab cd", "ef"}},
		{"a long word", rich("абвгдежз"), 3, []string{"абв", "где", "жз"}},
		{"an emoji on the border", rich("a🎤🎤"), 4, []string{"a🎤", "🎤"}},
		{"an emoji before the border", rich("a🎤🎤"), 3, []string{"a🎤", "🎤"}},
		{"markup counts", rich("abcde fg", bold(0, 8)), 12, []string{"<b>abcde</b>", "<b>fg</b>"}},
		{"markup of the first part", rich("abcde fg", bold(0, 5)), 12, []string{"<b>abcde</b>", "fg"}},
		{"markup up to the border", rich("abcde fg", bold(0, 6)), 12, []string{"<b>abcde</b>", "fg"}},
		{"room for markup around a letter", rich("ab", bold(0, 2), bold(0, 2)), 15, []string{"<b><b>a</b></b>", "<b><b>b</b></b>"}},
		{"no room for markup around an emoji", rich("🎤", bold(0, 2), bold(0, 2)), 15, []string{"🎤"}},
	} {
		if got := tc.text.split(tc.limit); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

var tagRe = regexp.MustCompile(`<[^>]+>`)

func TestSplitByParagraphsKeepsMarkupClosed(t *testing.T) {
	paragraph := strings.Repeat("слово ", 100) // 600 characters
	source := strings.TrimSpace(strings.Repeat(paragraph+"\n\n", 10))
	// Bold over the whole text: every part must close and reopen it
	parts := rich(source, entity(models.MessageEntityTypeBold, 0, len(source))).split(1000)
	if len(parts) < 6 {
		t.Fatalf("expected several parts, got %d", len(parts))
	}
	var words int
	for _, part := range parts {
		if htmlLen(part) > 1000 {
			t.Fatalf("part is longer than limit: %d", htmlLen(part))
		}
		if !strings.HasPrefix(part, "<b>") || !strings.HasSuffix(part, "</b>") {
			t.Fatalf("markup is not closed: %q…%q", part[:10], part[len(part)-10:])
		}
		words += len(strings.Fields(tagRe.ReplaceAllString(part, "")))
	}
	if words != 1000 {
		t.Fatalf("lost words: got %d of 1000", words)
	}
}

func TestSplitCountsMarkup(t *testing.T) {
	// 3000 visible characters, but every word carries a long link — far over
	// 4000 as HTML, like the event digest MAX once rejected
	var (
		source   strings.Builder
		entities []post.Entity
	)
	for i := range 300 {
		link := entity(models.MessageEntityTypeTextLink, i*10, 9) // "ссылка123 " is 10 UTF-16 code units
		link.URL = "https://example.com/" + strings.Repeat("x", 30)
		entities = append(entities, link)
		source.WriteString("ссылка123 ")
	}
	parts := rich(source.String(), entities...).split(textLimit)
	if len(parts) < 2 {
		t.Fatalf("expected split by markup length, got %d part(s)", len(parts))
	}
	for _, part := range parts {
		if htmlLen(part) > textLimit {
			t.Fatalf("part is longer than limit: %d", htmlLen(part))
		}
	}
}

func TestHardCutKeepsEmojiWhole(t *testing.T) {
	parts := rich(strings.Repeat("🎤", 3000)).split(textLimit)
	var emoji int
	for _, part := range parts {
		if !utf8.ValidString(part) || strings.ContainsRune(part, utf8.RuneError) {
			t.Fatalf("broken emoji in part")
		}
		emoji += utf8.RuneCountInString(part)
	}
	if emoji != 3000 {
		t.Fatalf("lost emoji: got %d of 3000", emoji)
	}
}

func TestExpensiveLinkKeepsAddressAndFitsEveryPart(t *testing.T) {
	address := "https://example.org/?" + strings.Repeat("&", 1000)
	parts := rich("🎤 Билет", post.Entity{Type: models.MessageEntityTypeTextLink, Length: 8, URL: address}).split(textLimit)
	var visible strings.Builder
	for _, part := range parts {
		if htmlLen(part) > textLimit || strings.ContainsRune(part, '�') {
			t.Fatalf("invalid part length=%d", htmlLen(part))
		}
		visible.WriteString(stdhtml.UnescapeString(tagRe.ReplaceAllString(part, "")))
	}
	if !strings.Contains(visible.String(), address) || !strings.HasPrefix(visible.String(), "🎤 Билет") {
		t.Fatal("label or address lost")
	}
}

func TestNestedMarkupCannotProduceOversizedPart(t *testing.T) {
	for offset := range 2 { // a broken entity can begin inside of the emoji
		var entities []post.Entity
		for range 600 {
			entities = append(entities, entity(models.MessageEntityTypeBold, offset, 2-offset))
		}
		text := rich("🎤", entities...)
		parts := text.split(textLimit)
		if len(parts) != 1 || parts[0] != "🎤" {
			t.Fatalf("offset %d: parts %q", offset, parts)
		}
		if len(text.Entities) != 600 {
			t.Fatal("split mutated the original entities")
		}
	}
}

// A link that does not fit becomes text, once for all the links to one address.
func TestAddressOfADroppedLinkIsShownOnce(t *testing.T) {
	link := func(offset int, address string) post.Entity {
		return post.Entity{Type: models.MessageEntityTypeTextLink, Offset: offset, Length: 2, URL: address}
	}
	long := "https://example.org/" + strings.Repeat("x", 2100)
	if got, want := rich("ab cd", link(0, long), link(3, long)).split(textLimit), []string{"ab cd\n\n" + long}; !slices.Equal(got, want) {
		t.Errorf("too long for MAX: %q", got)
	}
	// Each of these fits alone, but not both around one letter. The markup that
	// begins right after it stays.
	const short = "https://e.org"
	nested := rich("ab cd", link(0, short), link(0, short), entity(models.MessageEntityTypeBold, 1, 4))
	if got, want := nested.split(40), []string{"a<b>b cd</b>\n\n" + short}; !slices.Equal(got, want) {
		t.Errorf("too much markup: %q", got)
	}
}

func TestLongBareURLDoesNotCreateInvalidAnchor(t *testing.T) {
	address := "https://example.org/" + strings.Repeat("x", 2500)
	parts := rich(address, post.Entity{Type: models.MessageEntityTypeURL, Length: len(address)}).split(textLimit)
	if len(parts) != 1 || parts[0] != address {
		t.Fatalf("long bare URL changed or wrapped in an invalid anchor: %q", parts)
	}
}
