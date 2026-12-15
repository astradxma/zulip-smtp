package main

import (
	"strings"
	"testing"
)

func post(t *testing.T, rcpts []string, headers, body string) string {
	t.Helper()
	f := &fakeZulip{}
	if code := send(t, relay(t, f), rcpts, headers, body); code != 250 || len(f.posts) != 1 {
		t.Fatalf("code %d, %d posts", code, len(f.posts))
	}
	return f.posts[0].Get("content")
}

func TestInlineMentionOfCc(t *testing.T) {
	got := post(t, []string{"ops@channel.zulip", "ada@x.test"},
		"Cc: ada@x.test\r\n", "Requested by [[mention:Ada@X.test]], again [[mention:ada@x.test]].")
	want := "@**ada|7**\n\nRequested by @**ada|7**, again @**ada|7**."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestInlineMentionOutsideCcIsPlainText(t *testing.T) {
	got := post(t, []string{"ops@channel.zulip"}, "",
		"by [[mention:bob@x.test]] and [[mention:ghost@unknown]]")
	if got != "by bob and ghost@unknown" {
		t.Errorf("got %q", got)
	}
}

func TestInlineLookupFailureIsPlainText(t *testing.T) {
	f := &fakeZulip{userStatus: 503}
	if code := send(t, relay(t, f), []string{"ops@channel.zulip"}, "", "by [[mention:bob@x.test]]"); code != 250 {
		t.Fatalf("code %d", code)
	}
	if got := f.posts[0].Get("content"); got != "by bob@x.test" {
		t.Errorf("got %q", got)
	}
}

// Typed mention syntax stays defanged, even right beside a marker.
func TestInlineKeepsDefang(t *testing.T) {
	got := post(t, []string{"ops@channel.zulip", "ada@x.test"}, "Cc: ada@x.test\r\n",
		"@**all** [[mention:ada@x.test]] [[mention:@**all**]] [[mention:a*@x.test]]")
	want := "@**ada|7**\n\n@\u200b**all** @**ada|7** [[mention:@\u200b**all**]] [[mention:a*@x.test]]"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestInlineMalformedLeftAlone(t *testing.T) {
	body := "[[mention:oops]] [[mention:]] [[mention: a@b.c]] [[Mention:a@b.c]]"
	if got := post(t, []string{"ops@channel.zulip"}, "", body); got != body {
		t.Errorf("got %q", got)
	}
}

func TestInlineInDM(t *testing.T) {
	f := &fakeZulip{}
	if code := send(t, relay(t, f), []string{"ada@x.test"}, "Cc: ada@x.test\r\n", "hi [[mention:ada@x.test]]"); code != 250 {
		t.Fatalf("code %d", code)
	}
	if got := f.posts[0].Get("content"); got != "hi ada@x.test" {
		t.Errorf("got %q", got)
	}
}

func TestInlineLookupsAreBounded(t *testing.T) {
	var b strings.Builder
	for i := range 30 {
		b.WriteString("[[mention:u" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "@x.test]] ")
	}
	f := &fakeZulip{}
	if code := send(t, relay(t, f), []string{"ops@channel.zulip"}, "", b.String()); code != 250 {
		t.Fatalf("code %d", code)
	}
	if f.lookups > maxInlineLookups+1 { // +1 for AUTH
		t.Errorf("%d lookups", f.lookups)
	}
}
