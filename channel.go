package main

// Channel posting: a recipient of the form <channel>@channel.zulip posts to that
// Zulip channel instead of sending a DM. Nothing here is on the DM path.

import (
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message/mail"
)

// channelDomain marks a recipient as a channel. It is not a real mail domain.
const channelDomain = "channel.zulip"

// defaultTopic is used when the subject is empty. Deliberately not Zulip's
// "(no topic)", which organizations that require topics refuse.
const defaultTopic = "(no subject)"

// channelName reports whether addr is a channel address and, if so, which
// channel. The local part is percent-decoded, so "wet%20lab" is "wet lab".
func channelName(addr string) (name string, isChannel bool, err error) {
	at := strings.LastIndex(addr, "@")
	if at < 0 || !strings.EqualFold(addr[at+1:], channelDomain) {
		return "", false, nil
	}
	name, err = url.PathUnescape(addr[:at])
	if err == nil && (strings.TrimSpace(name) == "" || !utf8.ValidString(name)) {
		err = errors.New("not a channel name")
	}
	return name, true, err
}

func channelTopic(subject string) string {
	if t := oneLine(subject); t != "" {
		return t
	}
	return defaultTopic
}

// oneLine collapses whitespace and control characters, which an encoded header
// can smuggle in, into single spaces.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
}

// defang breaks Zulip's mention syntax (@**all**, @*group*, @_**name**) with a
// zero-width space, so text from the mail cannot ping anyone. Only Cc does.
var defang = strings.NewReplacer("@*", "@\u200b*", "@_*", "@\u200b_*").Replace

// reInline matches [[mention:<email>]]. The address cannot contain "*", so the
// marker cannot be (or hide) Zulip mention syntax.
var reInline = regexp.MustCompile(`\[\[mention:([^\s\[\]<>*@]+@[^\s\[\]<>*@]+)\]\]`)

// inlineMentions replaces each [[mention:<email>]] with whatever resolve says.
// Anything that does not match the pattern is left exactly as written.
func inlineMentions(body string, resolve func(email string) string) string {
	if !strings.Contains(body, "[[mention:") {
		return body
	}
	cache := map[string]string{}
	return reInline.ReplaceAllStringFunc(body, func(m string) string {
		email := reInline.FindStringSubmatch(m)[1]
		key := strings.ToLower(email)
		if _, ok := cache[key]; !ok {
			cache[key] = resolve(email)
		}
		return cache[key]
	})
}

// maxInlineLookups bounds the Zulip lookups one mail can cause for addresses
// that are not in Cc.
const maxInlineLookups = 10

// inlineResolver turns a marker into a mention only for someone in Cc. For
// anyone else it writes the name, or the address if Zulip does not say, which
// pings nobody: text typed into a mail must not be able to ping people.
func (s *session) inlineResolver(ccMention map[string]string) func(string) string {
	lookups := 0
	return func(email string) string {
		if m, ok := ccMention[strings.ToLower(email)]; ok {
			return m
		}
		if lookups < maxInlineLookups {
			lookups++
			if u, err := s.zulip.lookupUser(s.botEmail, s.botKey, email); err == nil && oneLine(u.FullName) != "" {
				return defang(oneLine(u.FullName))
			}
		}
		return email
	}
}

// channelContent puts the mentions above the body and truncates on a character
// boundary. Mentions come first, so truncation never removes one. The body must
// already be defanged.
func channelContent(mentions []string, body string) string {
	out := body
	if len(mentions) > 0 {
		out = strings.TrimSpace(strings.Join(mentions, " ") + "\n\n" + out)
	}
	if utf8.RuneCountInString(out) > zulipMaxContent {
		const marker = "\n\n[truncated by zulip-smtp]"
		out = string([]rune(out)[:zulipMaxContent-len(marker)]) + marker
	}
	return out
}

// ccPeople returns the Cc addresses that are people, without duplicates.
func ccPeople(cc []*mail.Address) []*mail.Address {
	seen := map[string]bool{}
	var people []*mail.Address
	for _, a := range cc {
		key := strings.ToLower(a.Address)
		if _, isChannel, _ := channelName(a.Address); isChannel || seen[key] {
			continue
		}
		seen[key] = true
		people = append(people, a)
	}
	return people
}

// mention returns the Zulip mention for a Cc address, or the person's name as
// plain text when Zulip has no such user.
//
// A failure that a retry could fix is returned as an error. It happens before
// anything is posted, so the retry cannot duplicate.
func (s *session) mention(a *mail.Address) (string, error) {
	user, err := s.zulip.lookupUser(s.botEmail, s.botKey, a.Address)
	if err == nil && user.FullName != "" && user.UserID != 0 {
		return user.mention(), nil
	}
	var ze *zulipError
	if errors.As(err, &ze) && ze.retryableOrAuth() {
		return "", ze.toSMTP()
	}

	slog.Info("cc not mentioned", "bot", s.botEmail, "cc", a.Address, "err", err)
	name := oneLine(a.Name)
	if name == "" {
		name, _, _ = strings.Cut(a.Address, "@")
	}
	return defang(name), nil
}

// postToChannel delivers a mail that has a channel among its recipients.
//
// ★ One mail is at most one POST. Everything that could make it two -- a second
// channel, a person who expects a DM -- is refused before anything is sent, so
// a retry never duplicates a part that already went out.
func (s *session) postToChannel(msg inbound, n int64, started time.Time) error {
	if len(s.channels) > 1 {
		return errRefused("one channel per message")
	}
	if msg.ccErr != nil {
		return errUnparseable(msg.ccErr)
	}
	people := ccPeople(msg.cc)

	inCc := map[string]bool{}
	for _, a := range people {
		inCc[strings.ToLower(a.Address)] = true
	}
	for _, to := range s.rcpts {
		if !inCc[strings.ToLower(to)] {
			return errRefused("a channel message cannot also DM people; put them in Cc to mention them")
		}
	}
	if s.maxPeople > 0 && len(people) > s.maxPeople {
		return errRefused("too many Cc addresses")
	}

	var mentions []string
	ccMention := map[string]string{}
	for _, a := range people {
		m, err := s.mention(a)
		if err != nil {
			return err
		}
		mentions = append(mentions, m)
		ccMention[strings.ToLower(a.Address)] = m
	}

	// Defang first, then resolve: only the mentions we produce survive.
	body := inlineMentions(defang(msg.body), s.inlineResolver(ccMention))

	channel := s.channels[0]
	err := s.zulip.sendChannelMessage(s.botEmail, s.botKey,
		channel, channelTopic(msg.subject), channelContent(mentions, body))
	log := slog.With("bot", s.botEmail, "channel", channel, "bytes", n,
		"ms", time.Since(started).Milliseconds())
	if err != nil {
		log.Info("delivery failed", "err", err)
		return err
	}
	log.Info("delivered")
	return nil
}
