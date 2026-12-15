package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// fakeZulip knows every email except *@unknown, and records what is posted.
type fakeZulip struct {
	mu         sync.Mutex
	posts      []url.Values
	userStatus int // when set, answers lookups of other users
	postStatus int // when set, answers posts
	lookups    int
}

func (f *fakeZulip) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fail := func(status int) {
		w.WriteHeader(status)
		io.WriteString(w, `{"result":"error","msg":"nope"}`)
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/api/v1/users/"); ok {
		f.lookups++
		switch {
		case name != "me" && f.userStatus != 0:
			fail(f.userStatus)
		case strings.HasSuffix(name, "@unknown"):
			fail(http.StatusBadRequest)
		default:
			local, _, _ := strings.Cut(name, "@")
			io.WriteString(w, `{"result":"success","user":{"full_name":"`+local+`","user_id":7}}`)
		}
		return
	}
	if f.postStatus != 0 {
		fail(f.postStatus)
		return
	}
	_ = r.ParseForm()
	f.posts = append(f.posts, r.PostForm)
	io.WriteString(w, `{"result":"success"}`)
}

// relay starts the real server against a fake Zulip and returns its address.
func relay(t *testing.T, f *fakeZulip) string {
	t.Helper()
	api := httptest.NewServer(f)
	t.Cleanup(api.Close)
	srv := newServer(config{zulipSite: api.URL, smtpDomain: "test", maxMessageBytes: 1 << 20, maxRecipients: 10})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return l.Addr().String()
}

// send delivers one mail and returns the SMTP code of the first failure, or 250.
func send(t *testing.T, addr string, rcpts []string, headers, body string) int {
	t.Helper()
	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	code := func(err error) int {
		var se *smtp.SMTPError
		if !errors.As(err, &se) {
			t.Fatalf("not an SMTP error: %v", err)
		}
		return se.Code
	}
	if err := c.Auth(sasl.NewPlainClient("", "bot@x.test", "key")); err != nil {
		return code(err)
	}
	if err := c.Mail("bot@x.test", nil); err != nil {
		return code(err)
	}
	for _, to := range rcpts {
		if err := c.Rcpt(to, nil); err != nil {
			return code(err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return code(err)
	}
	io.WriteString(w, headers+"Content-Type: text/plain; charset=utf-8\r\n\r\n"+body+"\r\n")
	if err := w.Close(); err != nil {
		return code(err)
	}
	return 250
}

func TestChannelPost(t *testing.T) {
	f := &fakeZulip{}
	code := send(t, relay(t, f),
		[]string{"wet%20lab@channel.zulip", "ada@x.test", "ghost@unknown"},
		"To: wet%20lab@channel.zulip\r\nCc: Ada <ada@x.test>, Gus Ghost <ghost@unknown>\r\nSubject: Run 42\r\n",
		"hi @**all** and @*devs* and @_**bob**")
	if code != 250 || len(f.posts) != 1 {
		t.Fatalf("code %d, %d posts", code, len(f.posts))
	}
	want := map[string]string{
		"type":    "stream",
		"to":      "wet lab",
		"topic":   "Run 42",
		"content": "@**ada|7** Gus Ghost\n\nhi @\u200b**all** and @\u200b*devs* and @\u200b_**bob**",
	}
	for k, v := range want {
		if got := f.posts[0].Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestChannelPostWithoutSubjectOrCc(t *testing.T) {
	f := &fakeZulip{}
	if code := send(t, relay(t, f), []string{"ops@Channel.Zulip"}, "", "body"); code != 250 {
		t.Fatalf("code %d", code)
	}
	if p := f.posts[0]; p.Get("topic") != "(no subject)" || p.Get("content") != "body" {
		t.Errorf("post = %v", p)
	}
}

// A refused mail must send nothing at all, or the retry would duplicate.
func TestChannelRefusals(t *testing.T) {
	cases := []struct {
		name    string
		rcpts   []string
		headers string
		fake    *fakeZulip
		want    int
	}{
		{"two channels", []string{"a@channel.zulip", "b@channel.zulip"}, "", &fakeZulip{}, 554},
		{"person in To", []string{"a@channel.zulip", "ada@x.test"}, "To: a@channel.zulip, ada@x.test\r\n", &fakeZulip{}, 554},
		{"bad escape", []string{"a%zz@channel.zulip"}, "", &fakeZulip{}, 550},
		{"unknown channel", []string{"a@channel.zulip"}, "", &fakeZulip{postStatus: 400}, 550},
		{"zulip down at post", []string{"a@channel.zulip"}, "", &fakeZulip{postStatus: 503}, 451},
		{"zulip down at lookup", []string{"a@channel.zulip", "ada@x.test"}, "Cc: ada@x.test\r\n", &fakeZulip{userStatus: 503}, 451},
		{"rate limited at lookup", []string{"a@channel.zulip", "ada@x.test"}, "Cc: ada@x.test\r\n", &fakeZulip{userStatus: 429}, 451},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := send(t, relay(t, c.fake), c.rcpts, c.headers, "body"); got != c.want {
				t.Errorf("code = %d, want %d", got, c.want)
			}
			if len(c.fake.posts) != 0 {
				t.Errorf("sent %v", c.fake.posts)
			}
		})
	}
}

func people(n int) (rcpts []string) {
	for i := range n {
		rcpts = append(rcpts, string(rune('a'+i))+"@x.test")
	}
	return rcpts
}

func TestRecipientLimit(t *testing.T) {
	f := &fakeZulip{}
	addr := relay(t, f)
	cc := people(10)
	if code := send(t, addr, append([]string{"a@channel.zulip"}, cc...), "Cc: "+strings.Join(cc, ", ")+"\r\n", "body"); code != 250 {
		t.Errorf("channel + 10 Cc: code %d", code)
	}
	if code := send(t, addr, people(11), "", "body"); code != 452 {
		t.Errorf("11 people: code %d, want 452", code)
	}
}

// Mail to people only is what it was before channels existed.
func TestDirectMessagesUnchanged(t *testing.T) {
	f := &fakeZulip{}
	addr := relay(t, f)
	code := send(t, addr, []string{"ada@x.test", "bob@x.test"},
		"To: ada@x.test\r\nCc: bob@x.test\r\nSubject: Reset\r\n", "hi @**all**")
	if code != 250 || len(f.posts) != 2 {
		t.Fatalf("code %d, %d posts", code, len(f.posts))
	}
	p := f.posts[1]
	if p.Get("type") != "direct" || p.Get("to") != `["bob@x.test"]` || p.Has("topic") ||
		p.Get("content") != "**Reset**\n\nhi @**all**" {
		t.Errorf("post = %v", p)
	}
	if code := send(t, addr, []string{"ghost@unknown"}, "", "body"); code != 550 {
		t.Errorf("unknown recipient: code %d, want 550", code)
	}
}

func TestChannelContentTruncatesOnCharacters(t *testing.T) {
	got := channelContent([]string{"@**ada|7**"}, strings.Repeat("é", zulipMaxContent))
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != zulipMaxContent ||
		!strings.HasPrefix(got, "@**ada|7**") {
		t.Errorf("bad truncation: %d characters", utf8.RuneCountInString(got))
	}
}
