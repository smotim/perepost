// Package post is the platform-independent model of a channel post: what the
// origin adapter parses, the relay delivers and the target adapter publishes.
package post

import (
	"bytes"
	"cmp"
	"io"
	"os"
	"strconv"
	"strings"
)

// Platform names are stored in the database.
type Platform string

const (
	Telegram Platform = "telegram"
	MAX      Platform = "max"
)

// Opposite is the platform at the other end of a route.
func (p Platform) Opposite() Platform {
	if p == Telegram {
		return MAX
	}

	return Telegram
}

// Key identifies a channel in the queue and the delivery journal.
type Key struct {
	Platform Platform
	ID       int64
}

func (k Key) String() string {
	return string(k.Platform) + ":" + strconv.FormatInt(k.ID, 10)
}

// ParseKey reads a key back from the form String gives.
func ParseKey(s string) (Key, error) {
	platform, number, _ := strings.Cut(s, ":")
	id, err := strconv.ParseInt(number, 10, 64)

	return Key{Platform: Platform(platform), ID: id}, err
}

// Channel is a resolved channel of either platform.
type Channel struct {
	Key
	Title string
}

// Sync tells which later changes of a post are applied to its copies.
type Sync struct{ Edits, Deletes bool }

func (s Sync) Union(other Sync) Sync {
	return Sync{Edits: s.Edits || other.Edits, Deletes: s.Deletes || other.Deletes}
}

// Kind is what an attachment is published as.
type Kind string

const (
	Image Kind = "image"
	Video Kind = "video"
	Audio Kind = "audio"
	File  Kind = "file"
)

// Visual attachments go together in one message, like an album.
func (k Kind) Visual() bool { return k == Image || k == Video }

// Media is an attachment of the original, not downloaded yet.
type Media struct {
	ID                      string // what the origin platform downloads it by
	URL                     string
	SourceID                string // stable identity for the delivery plan, never a temporary token
	Kind                    Kind
	Name                    string // empty when the platform did not tell, see FileName
	Size                    int64  // 0 when the platform did not tell
	Width, Height, Duration int
	Owner                   string // message the download link can be refreshed from
	Index                   int    // place among the attachments of the owner
}

// FileName is the name from the post, or a generic one.
func (m Media) FileName() string {
	generic := map[Kind]string{Image: "photo.jpg", Video: "video.mp4", Audio: "audio.ogg", File: "file"}

	return cmp.Or(m.Name, generic[m.Kind])
}

// Content is a parsed post, ready to be composed for any target.
type Content struct {
	Ref     string // points a human to the original
	Text    RichText
	Preview bool // whether the original shows a link preview
	Media   []Media
	Lost    bool     // part of the post cannot be mirrored
	Link    RichText // line leading to the original; empty when readers could not open it
}

// Empty reports a post with nothing to mirror: a pin or a new channel title.
func (c Content) Empty() bool { return len(c.Text.Units) == 0 && len(c.Media) == 0 && !c.Lost }

// Attached is downloaded media: in memory or on disk.
type Attached struct {
	Kind                    Kind
	Name                    string
	SourceID                string
	Size                    int64
	Width, Height, Duration int
	Data                    []byte
	Path                    string
}

// Open is called for every upload attempt: a file on disk is streamed, not
// loaded into memory, because a local Bot API server hands out up to 2 GB.
func (f Attached) Open() (io.ReadCloser, error) {
	if f.Path == "" {
		return io.NopCloser(bytes.NewReader(f.Data)), nil
	}
	file, err := os.Open(f.Path)
	if err != nil {
		return nil, WithoutPath(err)
	}

	return opened{file}, nil
}

// opened is a file that does not name its path in errors, see WithoutPath.
type opened struct{ file *os.File }

func (o opened) Read(p []byte) (int, error) {
	n, err := o.file.Read(p)

	return n, WithoutPath(err)
}

func (o opened) Close() error { return WithoutPath(o.file.Close()) }

// Remove deletes the downloaded file, so the disk does not fill up.
func (f Attached) Remove() error {
	if f.Path == "" {
		return nil
	}

	return WithoutPath(os.Remove(f.Path))
}

// Upload is an attachment ready to be published: a token when the target takes
// files separately, or the file itself when it goes inside the message.
type Upload struct {
	Kind     Kind
	SourceID string
	Token    string
	File     Attached
}

// CopyKind tells what a published copy holds, so an edit reaches the right part.
type CopyKind string

const (
	CopyText    CopyKind = "text"
	CopyCaption CopyKind = "caption"
	CopyMedia   CopyKind = "media"
)

// Copy is one message published by perepost.
type Copy struct {
	ID      string
	Kind    CopyKind
	Leaving bool // perepost is deleting it and may have managed to
}

// Message is one publication request. Text is in the format of the target:
// HTML for MAX, plain with entities for Telegram.
type Message struct {
	Text     string
	Entities []Entity
	Media    []Upload
	Quiet    bool
	Preview  bool
	Copies   []CopyKind // the messages it turns into: an album yields several
}
