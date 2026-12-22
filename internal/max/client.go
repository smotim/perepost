// Package max is the MAX side of the relay: it receives channel posts,
// downloads their files and publishes posts of the other platform.
package max

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	maxbot "github.com/max-messenger/max-bot-api-client-go/v2"
	"github.com/max-messenger/max-bot-api-client-go/v2/model"

	"github.com/smotim/perepost/certs"
	"github.com/smotim/perepost/internal/post"
)

type Options struct {
	// Pace is the least time between two requests to one channel.
	Pace time.Duration
	// MediaDir is where files of MAX posts wait for publication.
	MediaDir string
	// BaseURL and Media replace the MAX API and the client that downloads
	// attachments in tests.
	BaseURL string
	Media   *http.Client
}

// Client works with the MAX Bot API. The SDK repeats a POST even after a lost
// response, so messages are published and changed by single requests of its own.
type Client struct {
	sdk      *maxbot.Api
	uploads  maxbot.UploadAPI // the SDK again, with time to send a large file
	api      *http.Client     // short requests of the SDK and of get
	publish  *http.Client
	media    *http.Client
	baseURL  string
	token    string
	mediaDir string
}

func New(token string, o Options) (*Client, error) {
	transport, err := trustingTransport()
	if err != nil {
		return nil, err
	}
	// A large file may take long to send, but the answer must come soon after it.
	transport.ResponseHeaderTimeout = 5 * time.Minute
	paced := post.PacedTransport(transport, o.Pace)
	c := &Client{
		api:      &http.Client{Timeout: 30 * time.Second, Transport: failures{paced}},
		publish:  &http.Client{Timeout: 90 * time.Second, Transport: paced, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		media:    cmp.Or(o.Media, mediaClient(transport)),
		baseURL:  cmp.Or(o.BaseURL, "https://"+maxbot.DefaultHostV2),
		token:    token,
		mediaDir: o.MediaDir,
	}
	sdk := func(client *http.Client) (*maxbot.Api, error) {
		api, err := maxbot.NewApi(token, maxbot.WithHTTPClient(client), maxbot.WithBaseURL(c.baseURL))
		if err != nil {
			return nil, fmt.Errorf("не удалось подключиться к MAX: %w", err)
		}

		return api, nil
	}
	if c.sdk, err = sdk(c.api); err != nil {
		return nil, err
	}
	// From Telegram come files of up to 2 GB.
	uploading, err := sdk(&http.Client{Timeout: 30 * time.Minute, Transport: c.api.Transport})
	if err != nil {
		return nil, err
	}
	c.uploads = uploading.Upload
	if o.MediaDir != "" {
		if err := prepareMediaDir(o.MediaDir); err != nil {
			return nil, err
		}
	}

	return c, nil
}

// prepareMediaDir removes downloads an interrupted process left behind.
func prepareMediaDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "download-") {
			if err := os.Remove(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}

	return nil
}

// trustingTransport trusts the system roots plus the Russian root. Only MAX
// requests use it: Telegram and everything else keep the system roots alone.
func trustingTransport() (*http.Transport, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(certs.RussianRoot) {
		return nil, errors.New("не удалось прочитать встроенный корневой сертификат Минцифры")
	}

	transport := post.Transport()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}

	return transport, nil
}

// mediaClient downloads attachments. Their URLs come from posts, so it
// connects to public addresses only, including after redirects, and trusts the
// Russian root for Russian domains only.
func mediaClient(trusting *http.Transport) *http.Client {
	russian := trusting.Clone()
	russian.Proxy = nil
	russian.DialContext = dialPublic
	other := russian.Clone()
	other.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}

	return &http.Client{
		Transport: byDomain{russian: russian, other: other},
		Timeout:   10 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.User != nil || len(via) >= 5 {
				return http.ErrUseLastResponse
			}

			return nil
		},
	}
}

type byDomain struct{ russian, other http.RoundTripper }

func (t byDomain) RoundTrip(req *http.Request) (*http.Response, error) {
	if russianDomain(req.URL.Hostname()) {
		return t.russian.RoundTrip(req)
	}

	return t.other.RoundTrip(req)
}

func russianDomain(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, zone := range []string{".ru", ".su", ".xn--p1ai"} {
		if strings.HasSuffix(host, zone) {
			return true
		}
	}

	return false
}

var sharedIPv4 = netip.MustParsePrefix("100.64.0.0/10")

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 4 * time.Second}
	var dialErr error
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedIPv4.Contains(ip) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		dialErr = err
	}
	if dialErr != nil {
		return nil, fmt.Errorf("не удалось подключиться к публичному адресу вложения MAX: %w", dialErr)
	}

	return nil, errors.New("у вложения MAX нет публичного адреса")
}

// failures makes an error of every refusal before the SDK sees it: the SDK
// forgets the status and expects nothing but JSON. The SDK wraps the error
// together with the address, post.WithoutURL gets it back.
type failures struct{ next http.RoundTripper }

func (t failures) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	defer func() { _ = resp.Body.Close() }()

	return nil, failed(resp)
}

// failed tells what a refusal means for the request.
func failed(resp *http.Response) error {
	failure := &maxbot.Error{}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(failure) // a proxy answers with a page
	rejection := &post.Rejection{Message: describe("MAX ответил "+resp.Status, failure.Code, failure.Err, failure.Message), Cause: failure}
	switch {
	case !post.Refused(resp.StatusCode):
		return errors.New(rejection.Message)
	case resp.StatusCode == http.StatusTooManyRequests:
		rejection.Delay = post.RateLimitDelay(resp.Header.Get("Retry-After"))
	case resp.StatusCode == http.StatusUnauthorized:
		// The token is revoked: nothing is wrong with the request itself, and it
		// makes no sense to repeat it every few seconds.
		rejection.Delay = time.Minute
	case failure.IsAttachmentNotReady():
		rejection.Delay, rejection.Processing = 2*time.Second, true
	}

	return rejection
}

// describe joins what MAX told about a failure: any of it can be missing.
func describe(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), ": ")
}

// Resolve finds a channel by link (https://max.ru/name), name or id.
func (c *Client) Resolve(ctx context.Context, ref string) (post.Channel, error) {
	var chat model.Chat
	id, err := strconv.ParseInt(ref, 10, 64)
	numeric := err == nil
	if numeric {
		chat, err = c.sdk.Chats.GetChat(ctx, id)
	} else {
		err = c.get(ctx, "/chats/"+url.PathEscape(post.ChannelName(ref, "max.ru")), &chat)
	}
	if err = post.WithoutURL(err); err != nil {
		if !post.IsFinal(err) {
			return post.Channel{}, fmt.Errorf("не удалось проверить канал MAX %q: %w", ref, err)
		}
		hint := "проверьте, что бот — администратор канала"
		switch {
		case numeric && id > 0:
			hint = "у каналов MAX id отрицательный — попробуйте -" + ref
		case !numeric:
			hint += ", или укажите числовой id: он в адресной строке, если открыть канал на web.max.ru"
		}

		return post.Channel{}, fmt.Errorf("канал MAX %q не найден, %s (%w)", ref, hint, err)
	}
	if chat.Type != model.ChatTypeChannel {
		return post.Channel{}, fmt.Errorf("чат MAX «%s»: %w", chat.Title, post.ErrNotChannel)
	}

	return post.Channel{Key: post.Key{Platform: post.MAX, ID: chat.ChatID}, Title: chat.Title}, nil
}

// Check checks that the bot can still post to the channel.
func (c *Client) Check(ctx context.Context, channel post.Channel) error {
	member, err := c.sdk.Chats.GetMembership(ctx, channel.ID)
	if err != nil {
		return fmt.Errorf("не удалось проверить права бота в канале MAX «%s»: %w", channel.Title, post.WithoutURL(err))
	}
	if !member.IsAdmin && !member.IsOwner {
		return post.Final(fmt.Errorf("бот не администратор канала MAX «%s»: публиковать в канале могут только администраторы", channel.Title))
	}
	if !member.IsOwner && !slices.Contains(member.Permissions, "write") && !slices.Contains(member.Permissions, "post_edit_delete_message") {
		return post.Final(fmt.Errorf("боту нужно право публикации write в канале MAX «%s»", channel.Title))
	}

	return nil
}

// CheckSource checks that the bot receives the posts of the channel.
func (c *Client) CheckSource(ctx context.Context, channel post.Channel) error {
	member, err := c.sdk.Chats.GetMembership(ctx, channel.ID)
	if err != nil {
		return fmt.Errorf("не удалось проверить право чтения постов MAX «%s»: %w", channel.Title, post.WithoutURL(err))
	}
	if !member.IsOwner && (!member.IsAdmin || !slices.Contains(member.Permissions, "read_all_messages")) {
		return post.Final(fmt.Errorf("боту нужно право чтения сообщений в канале MAX «%s»", channel.Title))
	}

	return nil
}

// get calls the MAX API endpoints the client library lacks.
func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set(maxbot.AuthorizationHeader, c.token)

	resp, err := c.api.Do(req)
	if err != nil {
		return post.WithoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()

	return json.NewDecoder(resp.Body).Decode(out)
}
