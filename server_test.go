// SPDX-License-Identifier: MIT
// Copyright The Muster Authors

package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	linkJSON = `"link":{"url":"https://muster.example.org/alert-groups/1","label":"Open in Muster"}`
	postBody = `{"channel_id":"alerts","kind":"root","status":"firing","color":"#d32f2f","emoji":"x",` +
		`"title":"#42 HighErrorRate",` + linkJSON + `,"body":"b","buttons":[],"mentions":[],"notify":true}`
	editBody = `{"status":"acknowledged","color":"#f57c00","emoji":"x","title":"#42 HighErrorRate",` + linkJSON +
		`,"body":"b","buttons":[]}`
	layoutJSON = `{"number":42,"title":"HighErrorRate","status":{"key":"firing","word":"Firing"},` +
		`"summary":"","description":"5xx above 5%","fields":[{"name":"Severity","value":"critical"}],` +
		`"labels":[{"key":"service","value":"api"}],` +
		`"alerts":{"label":"pod","total":3,"values":[{"value":"api-1","resolved":false},{"value":"api-2","resolved":true}]},` +
		`"assignees":[{"name":"Bob","ref":null}],"owner":{"name":"Alice","ref":"a1","team":{"name":"SRE"}},` +
		`"notices":["Reopened ×2"],"links":[{"label":"Open in Muster","url":"https://muster.example.org/alert-groups/1"},` +
		`{"label":"Dashboard","url":"https://grafana.example.org/d/п"}]}`
	replyBody  = `{"thread_ref":null,"body":"b","buttons":[],"mentions":[],"notify":false}`
	dmBody     = `{"user_external_id":"u-alice","body":"Your code is 123456."}`
	pageFields = `"number":42,"title":"HighErrorRate","order":["fields","text","labels","alerts"],` +
		`"fields":[],"summary":"","description":"","labels":[],"alerts":null,"assignees":[],"owner":null,` +
		`"links":[{"label":"#42","url":"https://muster.example.org/alert-groups/42"}],`
	pageTail    = `Step 1 of the chain SRE · important\nHighErrorRate\n[#42](https://muster.example.org/alert-groups/42)\nRoute API · Team SRE`
	pageButtons = `"buttons":[{"label":"Acknowledge","style":"primary","data":"ack.1.signed"},` +
		`{"label":"Snooze 1h","style":"neutral","data":"snooze.1.signed"}]`
	pageBody = `{"user_external_id":"u-alice","body":"Page · critical\n` + pageTail + `",` + pageButtons +
		`,"layout":{` + pageFields + `"status":{"key":"firing","word":"Firing"},` +
		`"notices":["Page · critical","Step 1 of the chain SRE · important","Route API · Team SRE"]}}`
	pageEditBody = `{"chat_id":"chat-alice","body":"Page · critical\nAcknowledged by Alice at 03:21\n` + pageTail +
		`","layout":{` + pageFields + `"status":{"key":"acknowledged","word":"Acknowledged"},` +
		`"notices":["Page · critical","Acknowledged by Alice at 03:21","Step 1 of the chain SRE · important","Route API · Team SRE"]}}`
)

// withBody is a request body with its "body" replaced.
func withBody(body, text string) string {
	data, _ := json.Marshal(text)
	return strings.Replace(body, `"body":"b"`, `"body":`+string(data), 1)
}

// withButtons is a request body with n buttons whose data is data.
func withButtons(body string, n int, data string) string {
	buttons := make([]string, n)
	for i := range buttons {
		buttons[i] = fmt.Sprintf(`{"label":"B%d","style":"primary","data":%q}`, i, data)
	}
	return strings.Replace(body, `"buttons":[]`, `"buttons":[`+strings.Join(buttons, ",")+`]`, 1)
}

func answerBody(id string) string { return fmt.Sprintf(`{"event_id":%q,"text":"Done"}`, id) }

// pressID is the id of a press of the bot main with the update id.
func pressID(t testing.TB, b *Bridge, update string) string {
	t.Helper()
	id, err := b.eventID("main", EventTypePress, update)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// reportPress reports a press of message m1 by Alice for the bot main.
func reportPress(t testing.TB, b *Bridge, update string) string {
	t.Helper()
	err := b.Press(context.Background(), "main", Press{UpdateID: update, MessageID: "m1", Data: "d1", Chat: "chat-1",
		User: Person{ExternalId: "u-alice", DisplayName: "Alice Smith", Handle: new("alice")}})
	if err != nil {
		t.Fatal(err)
	}
	return pressID(t, b, update)
}

func TestHandlerServesEveryOperation(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	h := b.Handler()
	id := reportPress(t, b, "u1")
	tests := []struct {
		method, path string
		header       http.Header
		body         string
		status       int
		calls        string
	}{
		{http.MethodGet, "/v1/info", nil, "", http.StatusOK, ""},
		{http.MethodPost, "/v1/messages", key("k1"), postBody, http.StatusCreated, "PostMessage"},
		{http.MethodPatch, "/v1/messages/m1", nil, editBody, http.StatusOK, "EditMessage"},
		{http.MethodDelete, "/v1/messages/m1", nil, "", http.StatusNoContent, "DeleteMessage"},
		{http.MethodPost, "/v1/messages/m1/thread-replies", key("k2"), replyBody, http.StatusCreated, "ReplyInThread"},
		{http.MethodPost, "/v1/channels/alerts/check", nil, "", http.StatusOK, "CheckChannel"},
		{http.MethodGet, "/v1/users?handle=alice", nil, "", http.StatusOK, "FindUser"},
		{http.MethodPost, "/v1/direct-messages", key("k3"), dmBody, http.StatusCreated, "SendDirectMessage"},
		{http.MethodPut, "/v1/direct-messages/d1", nil, pageEditBody, http.StatusNoContent, "EditDirectMessage"},
		{http.MethodPost, "/v1/answers", key("k4"), answerBody(id), http.StatusOK, "AnswerEvent"},
		{http.MethodGet, "/v1/events?wait=0", nil, "", http.StatusOK, ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			before := m.count(tt.calls)
			rec := do(t, h, tt.method, tt.path, tokenMain, tt.header, tt.body)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tt.status, rec.Body)
			}
			if tt.calls != "" && m.count(tt.calls) != before+1 {
				t.Fatalf("%s was not called once", tt.calls)
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("the answer may be cached")
			}
		})
	}
}

func TestHandlerAnswers(t *testing.T) {
	b, _, _, _ := newTestBridge(t, nil)
	h := b.Handler()
	tests := []struct {
		method, path string
		header       http.Header
		body, want   string
	}{
		{http.MethodPost, "/v1/messages", key("k1"), postBody,
			`{"message_id":"m1","replayed":false,"truncated":false}`},
		{http.MethodPatch, "/v1/messages/m1", nil, editBody, `{"truncated":false}`},
		{http.MethodPost, "/v1/messages/m1/thread-replies", key("k2"), replyBody,
			`{"message_id":"r1","replayed":false,"thread_ref":"t-m1","truncated":false}`},
		{http.MethodPost, "/v1/channels/alerts/check", nil, "", `{"channel_id":"alerts","name":"Alerts"}`},
		{http.MethodGet, "/v1/users?handle=alice", nil, "",
			`{"items":[{"display_name":"Alice Smith","external_id":"u-alice","handle":"alice"}]}`},
		{http.MethodGet, "/v1/users?handle=nobody", nil, "", `{"items":[]}`},
		{http.MethodPost, "/v1/direct-messages", key("k3"), dmBody, `{"message_id":"d1","replayed":false}`},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rec := do(t, h, tt.method, tt.path, tokenMain, tt.header, tt.body)
			if got := rec.Body.String(); got != tt.want {
				t.Fatalf("answer = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDirectMessagePageSendReplayAndEdit(t *testing.T) {
	b, m, _, _ := newTestBridge(t, func(c *Config) { c.Capabilities.DirectMessages.BotCanStart = false })
	h := b.Handler()
	const path = "/v1/direct-messages"
	for i, body := range []string{pageBody, dmBody} {
		rec := do(t, h, http.MethodPost, path, tokenOther, key("page"), body)
		want := fmt.Sprintf(`{"chat_id":"chat-alice","message_id":"d1","replayed":%t}`, i > 0)
		if rec.Code != http.StatusCreated || rec.Body.String() != want {
			t.Fatalf("send %d answered %d %s, want %s", i, rec.Code, rec.Body, want)
		}
	}
	for _, id := range []string{"d1", "d1", "d%2F2"} {
		rec := do(t, h, http.MethodPut, path+"/"+id, tokenOther, nil, pageEditBody)
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("edit %q answered %d %s", id, rec.Code, rec.Body)
		}
	}
	calls := m.recorded()
	var send DirectMessageInput
	var edit EditDirectMessageInput
	if err := json.Unmarshal([]byte(pageBody), &send); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(pageEditBody), &edit); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 || calls[0].bot != "other" || calls[0].key != "page" ||
		!reflect.DeepEqual(calls[0].in, send) || send.Buttons == nil || len(*send.Buttons) != 2 ||
		(*send.Buttons)[0].Data != "ack.1.signed" || (*send.Buttons)[1].Data != "snooze.1.signed" {
		t.Fatalf("Page calls = %+v", calls)
	}
	for i, id := range []string{"d1", "d1", "d/2"} {
		call := calls[i+1]
		if call.method != "EditDirectMessage" || call.bot != "other" || call.id != id || !reflect.DeepEqual(call.in, edit) {
			t.Fatalf("edit %q = %+v", id, call)
		}
	}
	m.err = GoneError("The person deleted the Page.")
	wantProblem(t, do(t, h, http.MethodPut, path+"/d1", tokenOther, nil, pageEditBody), http.StatusNotFound, ClassGone)
	if got := poll(t, b, tokenOther, "?wait=0").Raw; len(got) != 0 {
		t.Fatalf("a deleted Page produced events %s", got)
	}
}

func TestDirectMessagePageRequiresChat(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	send := func() *httptest.ResponseRecorder {
		return do(t, b.Handler(), http.MethodPost, "/v1/direct-messages", tokenMain, key("page"), pageBody)
	}
	for _, chat := range []*string{nil, new(""), new(strings.Repeat("a", 513))} {
		m.dm = func(string, DirectMessageInput) (DirectMessageSent, error) {
			return DirectMessageSent{MessageId: "d1", ChatId: chat}, nil
		}
		wantProblem(t, send(), http.StatusInternalServerError, ClassTransient)
	}
	m.dm = nil
	if rec := send(); rec.Code != http.StatusCreated || decodeJSON(t, rec.Body.Bytes())["replayed"] != false {
		t.Fatalf("the failed send was stored: %d %s", rec.Code, rec.Body)
	}
}

func TestDirectMessagePageIDsBeforeReplay(t *testing.T) {
	const path = "/v1/direct-messages"
	boundary := strings.Repeat("界", 512)
	for _, id := range []string{"", boundary + "x", "a\x00b", "a\xffb"} {
		for _, invalid := range []DirectMessageSent{
			{ChatId: new(id), MessageId: "d1"}, {ChatId: new("chat-alice"), MessageId: id},
		} {
			b, m, _, _ := newTestBridge(t, nil)
			send := func() *httptest.ResponseRecorder {
				return do(t, b.Handler(), http.MethodPost, path, tokenMain, key("page"), pageBody)
			}
			m.dm = func(string, DirectMessageInput) (DirectMessageSent, error) { return invalid, nil }
			wantProblem(t, send(), http.StatusInternalServerError, ClassTransient)
			m.dm = func(string, DirectMessageInput) (DirectMessageSent, error) {
				return DirectMessageSent{ChatId: new(boundary), MessageId: boundary}, nil
			}
			for _, replayed := range []bool{false, true} {
				rec := send()
				out := decodeJSON(t, rec.Body.Bytes())
				if rec.Code != http.StatusCreated || out["replayed"] != replayed ||
					out["chat_id"] != boundary || out["message_id"] != boundary {
					t.Fatalf("retry with valid ids answered %d, replayed %v, want %t", rec.Code, out["replayed"], replayed)
				}
			}
			if m.count("SendDirectMessage") != 2 {
				t.Fatal("retry did not call the messenger exactly once")
			}
		}
	}
}

func TestDirectMessageExactFields(t *testing.T) {
	const path = "/v1/direct-messages"
	for _, before := range []bool{true, false} {
		b, m, _, _ := newTestBridge(t, nil)
		add := func(body, canonical, extensions string) string {
			if !strings.Contains(body, canonical) {
				t.Fatalf("missing field in fixture: %s", canonical)
			}
			both := canonical + "," + extensions
			if before {
				both = extensions + "," + canonical
			}
			return strings.Replace(body, canonical, both, 1)
		}
		withExtensions := func(body string) string {
			body = add(body, `"number":42`, `"nUmBeR":7,"future":{"name":"Other"}`)
			body = add(body, `"label":"#42"`, `"Label":"Other"`)
			body = add(body, `"title":"HighErrorRate"`, `"TITLE":"Other"`)
			return add(body, `"summary":""`, `"\u017fummary":"Other"`)
		}
		send := withExtensions(pageBody)
		send = add(send, `"user_external_id":"u-alice"`, `"USER_EXTERNAL_ID":"other","extra":true`)
		send = add(send, pageButtons, `"BUTTONS":[]`)
		send = add(send, `"data":"ack.1.signed"`, `"DATA":"other","extension":[1,2]`)
		send = add(send, `"label":"Snooze 1h"`, `"LABEL":false`)
		edit := add(withExtensions(pageEditBody), `"chat_id":"chat-alice"`, `"CHAT_ID":"other","new_field":{}`)
		if rec := do(t, b.Handler(), http.MethodPost, path, tokenMain, key("page"), send); rec.Code != http.StatusCreated {
			t.Fatalf("Page with extensions answered %d: %s", rec.Code, rec.Body)
		}
		if rec := do(t, b.Handler(), http.MethodPut, path+"/d1", tokenMain, nil, edit); rec.Code != http.StatusNoContent {
			t.Fatalf("edit with extensions answered %d: %s", rec.Code, rec.Body)
		}
		code := add(dmBody, `"user_external_id":"u-alice"`, `"BUTTONS":[],"LAYOUT":{}`)
		if rec := do(t, b.Handler(), http.MethodPost, path, tokenMain, key("code"), code); rec.Code != http.StatusCreated {
			t.Fatalf("code with extensions answered %d: %s", rec.Code, rec.Body)
		}
		var wantSend DirectMessageInput
		var wantEdit EditDirectMessageInput
		if err := json.Unmarshal([]byte(pageBody), &wantSend); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(pageEditBody), &wantEdit); err != nil {
			t.Fatal(err)
		}
		calls := m.recorded()
		if len(calls) != 3 || !reflect.DeepEqual(calls[0].in, wantSend) || !reflect.DeepEqual(calls[1].in, wantEdit) {
			t.Fatalf("an extension changed the direct message or its edit (extensions first: %t)", before)
		}
		if in := calls[2].in.(DirectMessageInput); in.Layout != nil || in.Buttons != nil {
			t.Errorf("an extension turned a code into a Page (extensions first: %t)", before)
		}
	}
}

func TestDirectMessagePageValidation(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	const path = "/v1/direct-messages"
	for _, body := range []string{
		pageBody + " {}",
		withButtons(strings.Replace(pageBody, pageButtons, `"buttons":[]`, 1), 4, "action"),
		strings.TrimSuffix(dmBody, "}") + "," + pageButtons + "}",
		withLayout(dmBody, `{"number":"bad"}`),
		strings.Replace(pageBody, "HighErrorRate", strings.Repeat("é", 501), 1),
		strings.Replace(pageBody, pageButtons, `"buttons":[{"label":"Ack","style":"primary","data":"bad data"}]`, 1),
	} {
		wantProblem(t, do(t, b.Handler(), http.MethodPost, path, tokenMain, key("page"), body), http.StatusBadRequest, ClassInvalid)
	}
	wantProblem(t, do(t, b.Handler(), http.MethodPut, path+"/d1", tokenMain, nil,
		strings.Replace(pageEditBody, `"chat_id":"chat-alice",`, "", 1)), http.StatusBadRequest, ClassInvalid)
	wantProblem(t, do(t, b.Handler(), http.MethodPut, path+"/d1", tokenMain, nil,
		strings.Replace(pageEditBody, "HighErrorRate", strings.Repeat("é", 501), 1)), http.StatusBadRequest, ClassInvalid)
	for _, id := range []string{"a%00b", "a%FFb"} {
		wantProblem(t, do(t, b.Handler(), http.MethodPut, path+"/"+id, tokenMain, nil, pageEditBody),
			http.StatusBadRequest, ClassInvalid)
	}
	for _, chat := range []string{`a\u0000b`, "a\xffb"} {
		wantProblem(t, do(t, b.Handler(), http.MethodPut, path+"/d1", tokenMain, nil,
			strings.Replace(pageEditBody, "chat-alice", chat, 1)), http.StatusBadRequest, ClassInvalid)
	}
	if len(m.recorded()) != 0 {
		t.Fatal("the messenger received an invalid Page")
	}
	b, _, _, _ = newTestBridge(t, func(c *Config) { c.Capabilities.Buttons = nil })
	wantProblem(t, do(t, b.Handler(), http.MethodPost, path, tokenMain, key("page"), pageBody), http.StatusBadRequest, ClassInvalid)
	plain := strings.Replace(pageBody, pageButtons+",", "", 1)
	plain = strings.Replace(plain, "Route API · Team SRE", `Route API · Team SRE\nOpen in Muster to act.`, 1)
	plain = strings.Replace(plain, `"Route API · Team SRE"]`, `"Route API · Team SRE","Open in Muster to act."]`, 1)
	plain = strings.TrimSuffix(plain, "}") + `,"Layout":null}`
	if rec := do(t, b.Handler(), http.MethodPost, path, tokenMain, key("page"), plain); rec.Code != http.StatusCreated {
		t.Fatalf("Page without buttons answered %d %s", rec.Code, rec.Body)
	} else if decodeJSON(t, rec.Body.Bytes())["chat_id"] != "chat-alice" {
		t.Fatal("a stray Layout key turned the Page into an Account link code")
	}
}

func TestHandlerUnderPrefix(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	h := http.StripPrefix("/bridge", b.Handler())
	if rec := do(t, h, http.MethodGet, "/bridge/v1/info", tokenMain, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("info under a prefix answered %d", rec.Code)
	}
	if rec := do(t, h, http.MethodPatch, "/bridge/v1/messages/a%2Fb", tokenMain, nil, editBody); rec.Code != http.StatusOK {
		t.Fatalf("edit under a prefix answered %d: %s", rec.Code, rec.Body)
	}
	if calls := m.recorded(); calls[0].id != "a/b" {
		t.Fatalf("the messenger got the message id %q", calls[0].id)
	}
}

func TestUnauthorized(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	tests := []struct {
		name, path, authorization string
	}{
		{"no header", "/v1/info", ""},
		{"wrong token", "/v1/info", "Bearer wrong"},
		{"Basic scheme", "/v1/info", "Basic " + tokenMain},
		{"no token", "/v1/info", "Bearer"},
		{"empty token", "/v1/info", "Bearer "},
		{"token without scheme", "/v1/info", tokenMain},
		{"unknown path", "/v1/nothing", "Bearer wrong"},
		{"post", "/v1/messages", "Bearer wrong"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.path, strings.NewReader(postBody))
			if tt.path == "/v1/info" {
				r.Method = http.MethodGet
			}
			r.Header.Set("Idempotency-Key", "k1")
			r.Header.Set("Content-Type", "application/json")
			if tt.authorization != "" {
				r.Header.Set("Authorization", tt.authorization)
			}
			rec := httptest.NewRecorder()
			b.Handler().ServeHTTP(rec, r)
			p := wantProblem(t, rec, http.StatusUnauthorized, ClassForbidden)
			if rec.Header().Get("WWW-Authenticate") != "Bearer" || detailOf(p) != "The token is missing or wrong." {
				t.Fatalf("401 without WWW-Authenticate or detail: %s", rec.Body)
			}
		})
	}
	if calls := m.recorded(); len(calls) != 0 {
		t.Fatalf("the messenger was called: %v", calls)
	}
	if rec := do(t, b.Handler(), http.MethodGet, "/v1/info", "", http.Header{"Authorization": {"bearer  " +
		tokenMain}}, ""); rec.Code != http.StatusOK {
		t.Fatalf("a lower-case scheme answered %d", rec.Code)
	}
}

func TestTokenSelectsBot(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	for _, tt := range []struct{ token, bot string }{{tokenMain, "main"}, {tokenOther, "other"}} {
		if rec := do(t, b.Handler(), http.MethodPost, "/v1/channels/alerts/check", tt.token, nil, ""); rec.Code != http.StatusOK {
			t.Fatalf("check answered %d", rec.Code)
		}
		calls := m.recorded()
		if got := calls[len(calls)-1].bot; got != tt.bot {
			t.Fatalf("the token of %s called the messenger with the bot %s", tt.bot, got)
		}
	}
}

func TestNotServedOperations(t *testing.T) {
	b, m, _, _ := newTestBridge(t, func(c *Config) {
		c.UserLookup = ""
		c.Capabilities.DirectMessages = nil
		c.Capabilities.Delete = nil
		c.EventDelivery = []InfoEventDelivery{InfoEventDeliveryPush}
	})
	for _, tt := range []struct {
		method, path string
		header       http.Header
		body         string
	}{
		{http.MethodGet, "/v1/users?handle=alice", nil, ""},
		{http.MethodPost, "/v1/direct-messages", key("k1"), dmBody},
		{http.MethodDelete, "/v1/messages/m1", nil, ""},
		{http.MethodGet, "/v1/events", nil, ""},
	} {
		rec := do(t, b.Handler(), tt.method, tt.path, tokenMain, tt.header, tt.body)
		p := wantProblem(t, rec, http.StatusNotFound, ClassInvalid)
		if detailOf(p) != "This bridge does not serve this operation." {
			t.Fatalf("%s %s: detail %q", tt.method, tt.path, detailOf(p))
		}
	}
	if len(m.recorded()) != 0 {
		t.Fatal("the messenger was called")
	}
}

func TestUnknownPathAndMethod(t *testing.T) {
	b, _, _, _ := newTestBridge(t, nil)
	for _, tt := range []struct{ method, path string }{
		{http.MethodGet, "/v1/nothing"},
		{http.MethodPut, "/v1/info"},
		{http.MethodPost, "/v1/info"},
		{http.MethodGet, "/v2/info"},
		{http.MethodGet, "/"},
	} {
		rec := do(t, b.Handler(), tt.method, tt.path, tokenMain, nil, "")
		wantProblem(t, rec, http.StatusNotFound, ClassInvalid)
	}
}

func TestRefusesSpecMismatch(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	long := strings.Repeat("S", 513)
	ct := func(v string) http.Header { return http.Header{"Idempotency-Key": {"k1"}, "Content-Type": {v}} }
	tests := []struct {
		name, method, path string
		header             http.Header
		body, want         string
	}{
		{"missing member", http.MethodPost, "/v1/messages", key("k1"), strings.Replace(postBody, `"kind":"root",`, "", 1),
			`body /kind: property "kind" is missing`},
		{"wrong type", http.MethodPost, "/v1/messages", key("k1"), strings.Replace(postBody, `"notify":true`,
			`"notify":"SECRETX"`, 1), "body /notify: value must be a boolean"},
		{"bad colour", http.MethodPost, "/v1/messages", key("k1"), strings.Replace(postBody, `"#d32f2f"`,
			`"SECRETX"`, 1), `body /color: string doesn't match the regular expression "^#[0-9a-f]{6}$"`},
		{"bad button data", http.MethodPost, "/v1/messages", key("k1"), withButtons(postBody, 1, "SECRET X"),
			"body /buttons/0/data: string doesn't match the regular expression"},
		{"text/plain", http.MethodPost, "/v1/messages", ct("text/plain"), postBody,
			`body: header Content-Type has unexpected value "text/plain"`},
		{"not JSON", http.MethodPost, "/v1/messages", key("k1"), `{"SECRETX`, "body: failed to decode request body"},
		{"no body", http.MethodPost, "/v1/messages", ct("application/json"), "",
			"body: value is required but missing"},
		{"missing thread_ref", http.MethodPost, "/v1/messages/m1/thread-replies", key("k1"),
			strings.Replace(replyBody, `"thread_ref":null,`, "", 1), `body /thread_ref: property "thread_ref" is missing`},
		{"wait 61", http.MethodGet, "/v1/events?wait=61", nil, "",
			"parameter wait in query: number must be at most 60"},
		{"wait not a number", http.MethodGet, "/v1/events?wait=SECRETX", nil, "", "parameter wait in query:"},
		{"long cursor", http.MethodGet, "/v1/events?cursor=" + strings.Repeat("c", 1025), nil, "",
			"parameter cursor in query: maximum string length is 1024"},
		{"empty handle", http.MethodGet, "/v1/users?handle=", nil, "",
			"parameter handle in query: minimum string length is 1"},
		{"no handle", http.MethodGet, "/v1/users", nil, "", "parameter handle in query: value is required but missing"},
		{"long channel id", http.MethodPost, "/v1/channels/" + long + "/check", nil, "",
			"parameter channel_id in path: maximum string length is 512"},
		{"long message id", http.MethodPatch, "/v1/messages/" + long, nil, editBody,
			"parameter message_id in path: maximum string length is 512"},
		{"bad event id", http.MethodPost, "/v1/answers", key("k1"), `{"event_id":"SECRET X","text":"t"}`,
			`body /event_id: string doesn't match the regular expression "^[!-~]{1,200}$"`},
		{"long direct message", http.MethodPost, "/v1/direct-messages", key("k1"),
			`{"user_external_id":"u","body":"` + strings.Repeat("S", 2001) + `"}`,
			"body /body: maximum string length is 2000"},
		{"no key", http.MethodPost, "/v1/messages", nil, postBody,
			"Send an Idempotency-Key header of 1 to 255 visible ASCII characters (no spaces)."},
		{"key with a space", http.MethodPost, "/v1/messages", key("SECRET X"), postBody,
			"Send an Idempotency-Key header of 1 to 255 visible ASCII characters (no spaces)."},
		{"long key", http.MethodPost, "/v1/messages", key(strings.Repeat("k", 256)), postBody,
			"Send an Idempotency-Key header"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.header.Get("Idempotency-Key") == "k1" {
				tt.header.Set("Idempotency-Key", "k-"+strings.ReplaceAll(tt.name, " ", "-"))
			}
			rec := do(t, b.Handler(), tt.method, tt.path, tokenMain, tt.header, tt.body)
			p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid)
			d := detailOf(p)
			t.Logf("detail: %s", d)
			if !strings.Contains(d, tt.want) {
				t.Fatalf("detail %q does not say %q", d, tt.want)
			}
			if strings.Contains(d, "SECRET") || strings.Contains(d, "SSSS") {
				t.Fatalf("detail %q carries the value", d)
			}
		})
	}
	if calls := m.recorded(); len(calls) != 0 {
		t.Fatalf("the messenger was called: %v", calls)
	}
}

func TestRefusesBodyOverFourMiB(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	padded := func(n int) string { return postBody + strings.Repeat(" ", n-len(postBody)) }
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), padded(4<<20)); rec.Code != http.StatusCreated {
		t.Fatalf("a body of 4 MiB answered %d: %s", rec.Code, rec.Body)
	}
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k2"), padded(4<<20+1))
	if p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid); detailOf(p) != "The request body exceeds 4 MiB, the most this bridge reads." {
		t.Fatalf("detail %q", detailOf(p))
	}
	if m.count("PostMessage") != 1 {
		t.Fatal("the messenger was called for the body over 4 MiB")
	}
}

func TestRefusesLongBody(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	tests := []struct {
		method, path string
		header       http.Header
		body         string
		status       int
	}{
		{http.MethodPost, "/v1/messages", key("k1"), postBody, http.StatusCreated},
		{http.MethodPatch, "/v1/messages/m1", nil, editBody, http.StatusOK},
		{http.MethodPost, "/v1/messages/m1/thread-replies", key("k2"), replyBody, http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			calls := len(m.recorded())
			rec := do(t, b.Handler(), tt.method, tt.path, tokenMain, tt.header,
				withBody(tt.body, strings.Repeat("é", 500)))
			if rec.Code != tt.status {
				t.Fatalf("a body of 500 code points answered %d: %s", rec.Code, rec.Body)
			}
			if tt.header != nil {
				tt.header = key(tt.header.Get("Idempotency-Key") + "-long")
			}
			rec = do(t, b.Handler(), tt.method, tt.path, tokenMain, tt.header, withBody(tt.body, strings.Repeat("é", 501)))
			p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid)
			want := "The body is 501 code points long; this bridge takes at most 500 (limits.max_body_length)."
			if detailOf(p) != want {
				t.Fatalf("detail %q, want %q", detailOf(p), want)
			}
			if len(m.recorded()) != calls+1 {
				t.Fatal("the messenger was called for the long body")
			}
		})
	}
}

func TestRefusesButtonsWithoutFeature(t *testing.T) {
	b, m, _, _ := newTestBridge(t, func(c *Config) { c.Capabilities.Buttons = nil })
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), withButtons(postBody, 1, "d"))
	if p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid); detailOf(p) != "This bridge does not offer "+
		"buttons (capabilities.buttons)." {
		t.Fatalf("detail %q", detailOf(p))
	}
	if len(m.recorded()) != 0 {
		t.Fatal("the messenger was called")
	}
}

func TestRefusesTooManyButtons(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	if rec := do(t, b.Handler(), http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withButtons(editBody, 3, "d")); rec.Code != http.StatusOK {
		t.Fatalf("3 buttons answered %d", rec.Code)
	}
	rec := do(t, b.Handler(), http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withButtons(editBody, 4, "d"))
	if p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid); detailOf(p) != "The message has 4 buttons; "+
		"this bridge takes at most 3 (capabilities.buttons.max_per_message)." {
		t.Fatalf("detail %q", detailOf(p))
	}
	if m.count("EditMessage") != 1 {
		t.Fatal("the messenger was called for 4 buttons")
	}
}

func TestCheckButtonsDataMaxBytes(t *testing.T) {
	caps := &Capabilities_Buttons{MaxPerMessage: 5, MaxPerRow: 5, DataMaxBytes: 64}
	ok := Button{Label: "a", Style: ButtonStylePrimary, Data: strings.Repeat("d", 64)}
	if e := checkButtons([]Button{ok}, caps); e != nil {
		t.Fatalf("64 bytes of data: %v", e)
	}
	long := Button{Label: "b", Style: ButtonStylePrimary, Data: strings.Repeat("d", 65)}
	e := checkButtons([]Button{ok, long}, caps)
	want := "Button 2 carries 65 bytes of data; this bridge takes at most 64 (capabilities.buttons.data_max_bytes)."
	if e == nil || e.Class != ClassInvalid || e.Detail != want {
		t.Fatalf("65 bytes of data: %v", e)
	}
}

func TestPathValuesAreDecoded(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	for _, tt := range []struct{ path, id string }{
		{"/v1/messages/a%2Fb", "a/b"},
		{"/v1/messages/%2E%2E", ".."},
		{"/v1/messages/x%20y", "x y"},
	} {
		if rec := do(t, b.Handler(), http.MethodPatch, tt.path, tokenMain, nil, editBody); rec.Code != http.StatusOK {
			t.Fatalf("%s answered %d: %s", tt.path, rec.Code, rec.Body)
		}
		calls := m.recorded()
		if got := calls[len(calls)-1].id; got != tt.id {
			t.Fatalf("%s: the messenger got %q, want %q", tt.path, got, tt.id)
		}
	}
}

func TestInvalidMessengerAnswer(t *testing.T) {
	b, m, _, logs := newTestBridge(t, nil)
	m.post = func(string, MessageInput) (MessagePosted, error) { return MessagePosted{MessageId: ""}, nil }
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	if p := wantProblem(t, rec, http.StatusInternalServerError, ClassTransient); detailOf(p) != detailMessenger {
		t.Fatalf("detail %q", detailOf(p))
	}
	log := logs.String()
	if !strings.Contains(log, "level=ERROR") || !strings.Contains(log,
		`msg="bridge: the messenger's answer does not match api/bridge.yaml"`) ||
		!strings.Contains(log, "problem=\"/message_id: minimum string length is 1\"") {
		t.Fatalf("log = %s", log)
	}
	m.post = nil
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); rec.Code != http.StatusCreated ||
		m.count("PostMessage") != 2 {
		t.Fatalf("the retry answered %d after %d calls", rec.Code, m.count("PostMessage"))
	}
}

func TestInvalidAnswersOfEachOperation(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	m.reply = func(string, string, ThreadReplyInput) (ThreadReplyPosted, error) {
		return ThreadReplyPosted{MessageId: "r1", ThreadRef: strings.Repeat("t", 513)}, nil
	}
	m.find = func(string, string) (*Person, error) { return &Person{ExternalId: "u"}, nil }
	m.answer = func(string, ReportedEvent, string) (AnswerShownShownAs, error) { return "banner", nil }
	id := reportPress(t, b, "u1")
	for _, tt := range []struct {
		method, path string
		header       http.Header
		body         string
	}{
		{http.MethodPost, "/v1/messages/m1/thread-replies", key("k1"), replyBody},
		{http.MethodGet, "/v1/users?handle=x", nil, ""},
		{http.MethodPost, "/v1/answers", key("k2"), answerBody(id)},
	} {
		rec := do(t, b.Handler(), tt.method, tt.path, tokenMain, tt.header, tt.body)
		wantProblem(t, rec, http.StatusInternalServerError, ClassTransient)
	}
}

func TestChannelNameIsCut(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	m.check = func(string, string) (string, error) { return strings.Repeat("é", 250), nil }
	var got ChannelCheck
	rec := do(t, b.Handler(), http.MethodPost, "/v1/channels/alerts/check", tokenMain, nil, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Name != strings.Repeat("é", 200) {
		t.Fatalf("name %q (%v)", got.Name, err)
	}
	m.check = func(string, string) (string, error) { return "", nil }
	rec = do(t, b.Handler(), http.MethodPost, "/v1/channels/ops/check", tokenMain, nil, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Name != "ops" || got.ChannelId != "ops" {
		t.Fatalf("answer %s (%v)", rec.Body, err)
	}
}

func TestIdempotencyKeyFromContext(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("key-1"), postBody)
	do(t, b.Handler(), http.MethodPatch, "/v1/messages/m1", tokenMain, nil, editBody)
	calls := m.recorded()
	if calls[0].key != "key-1" || calls[1].key != "" {
		t.Fatalf("keys %q and %q", calls[0].key, calls[1].key)
	}
	if IdempotencyKeyFrom(context.Background()) != "" {
		t.Fatal("a context without a key has one")
	}
}

// idempotentRequests are the operations with an Idempotency-Key, each with a valid body.
func idempotentRequests(t testing.TB, b *Bridge) []struct{ name, path, body, method string } {
	t.Helper()
	id := reportPress(t, b, "u-idempotent")
	return []struct{ name, path, body, method string }{
		{"PostMessage", "/v1/messages", postBody, http.MethodPost},
		{"ReplyInThread", "/v1/messages/m1/thread-replies", replyBody, http.MethodPost},
		{"SendDirectMessage", "/v1/direct-messages", dmBody, http.MethodPost},
		{"AnswerEvent", "/v1/answers", answerBody(id), http.MethodPost},
	}
}

func TestIdempotentReplay(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	for _, tt := range idempotentRequests(t, b) {
		t.Run(tt.name, func(t *testing.T) {
			first := do(t, b.Handler(), tt.method, tt.path, tokenMain, key("same-"+tt.name), tt.body)
			if first.Code >= 300 {
				t.Fatalf("first answered %d: %s", first.Code, first.Body)
			}
			for _, body := range []string{tt.body, `{"other":"body"}`, "not even JSON"} {
				again := do(t, b.Handler(), tt.method, tt.path, tokenMain, key("same-"+tt.name), body)
				if again.Code != first.Code {
					t.Fatalf("the repeat answered %d, the first %d", again.Code, first.Code)
				}
				want := decodeJSON(t, first.Body.Bytes())
				if want["replayed"] != false {
					t.Fatalf("the first answer is replayed: %s", first.Body)
				}
				want["replayed"] = true
				got := decodeJSON(t, again.Body.Bytes())
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("the repeat answered %v, want %v", got, want)
				}
			}
			if n := m.count(tt.name); n != 1 {
				t.Fatalf("the messenger's %s was called %d times", tt.name, n)
			}
		})
	}
}

func TestIdempotencyPerToken(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenOther, key("k1"), postBody)
	if rec.Code != http.StatusCreated || decodeJSON(t, rec.Body.Bytes())["replayed"] != false {
		t.Fatalf("the key under another token answered %d %s", rec.Code, rec.Body)
	}
	calls := m.recorded()
	if len(calls) != 2 || calls[0].bot != "main" || calls[1].bot != "other" {
		t.Fatalf("calls %v", calls)
	}
}

func TestIdempotencyInFlight(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	m.entered, m.block = make(chan string, 1), make(chan struct{})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody) }()
	<-m.entered
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	if p := wantProblem(t, rec, http.StatusInternalServerError, ClassTransient); detailOf(p) != "A request with "+
		"this Idempotency-Key is still running." {
		t.Fatalf("detail %q", detailOf(p))
	}
	close(m.block)
	if first := <-done; first.Code != http.StatusCreated {
		t.Fatalf("the first answered %d", first.Code)
	}
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); decodeJSON(t,
		rec.Body.Bytes())["replayed"] != true {
		t.Fatalf("after the first ended: %s", rec.Body)
	}
}

func TestIdempotencyFailureStoresNothing(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	m.post = func(string, MessageInput) (MessagePosted, error) { return MessagePosted{}, TransientError("down") }
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); rec.Code != http.StatusInternalServerError {
		t.Fatalf("the failure answered %d", rec.Code)
	}
	m.post = nil
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); rec.Code != http.StatusCreated ||
		decodeJSON(t, rec.Body.Bytes())["replayed"] != false {
		t.Fatalf("the retry answered %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k2"), "{}"); rec.Code != http.StatusBadRequest {
		t.Fatalf("an invalid request answered %d", rec.Code)
	}
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k2"), postBody); rec.Code != http.StatusCreated ||
		decodeJSON(t, rec.Body.Bytes())["replayed"] != false {
		t.Fatalf("the retry of an invalid request answered %d %s", rec.Code, rec.Body)
	}
	if m.count("PostMessage") != 3 {
		t.Fatalf("the messenger was called %d times", m.count("PostMessage"))
	}
}

func TestIdempotencyKeysLive24Hours(t *testing.T) {
	b, m, clk, _ := newTestBridge(t, nil)
	do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	clk.Advance(24*time.Hour - time.Nanosecond)
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); decodeJSON(t,
		rec.Body.Bytes())["replayed"] != true {
		t.Fatalf("the key was gone before 24 hours: %s", rec.Body)
	}
	clk.Advance(time.Nanosecond)
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); decodeJSON(t,
		rec.Body.Bytes())["replayed"] != false {
		t.Fatalf("the key was kept after 24 hours: %s", rec.Body)
	}
	if m.count("PostMessage") != 2 {
		t.Fatalf("the messenger was called %d times", m.count("PostMessage"))
	}
}

// A request whose messenger ignores ctx can outlive its claim of the key. A retry then claims the key anew, and when
// the first request fails at last, its release must not free the retry's claim: a third request still finds the key
// running, and the retry's answer is the one stored.
func TestStaleRequestKeepsTheRetrysClaim(t *testing.T) {
	b, m, clk, _ := newTestBridge(t, nil)
	// The first two calls wait for their gate; a third, which only a freed claim lets through, answers at once.
	gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
	entered := make(chan int, 3)
	var calls atomic.Int32
	m.post = func(string, MessageInput) (MessagePosted, error) {
		n := int(calls.Add(1)) - 1
		entered <- n
		if n < len(gates) {
			<-gates[n]
		}
		if n == 0 {
			return MessagePosted{}, errors.New("the messenger never answered")
		}
		return MessagePosted{MessageId: fmt.Sprint("m-call-", n)}, nil
	}
	answers := make(chan *httptest.ResponseRecorder, 2)
	send := func() { answers <- do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody) }

	go send()
	<-entered
	clk.Advance(keyClaimTTL)
	go send()
	if n := <-entered; n != 1 {
		t.Fatalf("call %d entered, want the retry's", n)
	}
	close(gates[0])
	if first := <-answers; first.Code != http.StatusInternalServerError {
		t.Fatalf("the stale request answered %d", first.Code)
	}
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	if p := wantProblem(t, rec, http.StatusInternalServerError, ClassTransient); detailOf(p) != "A request with "+
		"this Idempotency-Key is still running." {
		t.Fatalf("detail %q: the stale request freed the retry's claim", detailOf(p))
	}
	close(gates[1])
	if retry := <-answers; retry.Code != http.StatusCreated {
		t.Fatalf("the retry answered %d", retry.Code)
	}
	again := decodeJSON(t, do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody).Body.Bytes())
	if again["replayed"] != true || again["message_id"] != "m-call-1" {
		t.Fatalf("the key answers %v, want the retry's answer replayed", again)
	}
	if n := m.count("PostMessage"); n != 2 {
		t.Fatalf("the messenger was called %d times", n)
	}
}

func TestPanicReleasesKey(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	m.post = func(string, MessageInput) (MessagePosted, error) { panic("boom") }
	rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	wantProblem(t, rec, http.StatusInternalServerError, ClassTransient)
	m.post = nil
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody); rec.Code != http.StatusCreated {
		t.Fatalf("the retry after a panic answered %d: %s", rec.Code, rec.Body)
	}
}

// failingStore is a memory store whose methods fail while their error is set; it is safe while pushers use it.
type failingStore struct {
	Store

	mu     sync.Mutex
	errs   map[string]error
	state  *KeyClaim
	before func(method string)
}

func newFailingStore() *failingStore {
	return &failingStore{Store: NewMemoryStore(), errs: map[string]error{}}
}

// fail makes the method fail with err, or work again with nil.
func (s *failingStore) fail(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs[method] = err
}

func (s *failingStore) claimAs(c *KeyClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = c
}

func (s *failingStore) err(method string) error {
	s.mu.Lock()
	before := s.before
	err := s.errs[method]
	s.mu.Unlock()
	if before != nil {
		before(method)
	}
	return err
}

func (s *failingStore) ClaimKey(ctx context.Context, bot, key string, now, until time.Time) (KeyClaim, error) {
	if err := s.err("ClaimKey"); err != nil {
		return KeyClaim{}, err
	}
	s.mu.Lock()
	state := s.state
	s.mu.Unlock()
	if state != nil {
		return *state, nil
	}
	return s.Store.ClaimKey(ctx, bot, key, now, until)
}

func (s *failingStore) SaveKey(ctx context.Context, bot, key, claimID string, a StoredAnswer, until time.Time) error {
	if err := s.err("SaveKey"); err != nil {
		return err
	}
	return s.Store.SaveKey(ctx, bot, key, claimID, a, until)
}

func (s *failingStore) ReleaseKey(ctx context.Context, bot, key, claimID string) error {
	if err := s.err("ReleaseKey"); err != nil {
		return err
	}
	return s.Store.ReleaseKey(ctx, bot, key, claimID)
}

func (s *failingStore) AppendEvent(ctx context.Context, bot string, ev StoredEvent, now time.Time) (bool, error) {
	if err := s.err("AppendEvent"); err != nil {
		return false, err
	}
	return s.Store.AppendEvent(ctx, bot, ev, now)
}

func (s *failingStore) EventsAfter(ctx context.Context, bot, cursor string, limit int, now time.Time) ([]StoredEvent,
	string, error,
) {
	if err := s.err("EventsAfter"); err != nil {
		return nil, "", err
	}
	return s.Store.EventsAfter(ctx, bot, cursor, limit, now)
}

func (s *failingStore) FindEvent(ctx context.Context, bot, id string, now time.Time) (StoredEvent, bool, error) {
	if err := s.err("FindEvent"); err != nil {
		return StoredEvent{}, false, err
	}
	return s.Store.FindEvent(ctx, bot, id, now)
}

func TestStoreFailures(t *testing.T) {
	store := newFailingStore()
	b, m, _, logs := newTestBridge(t, func(c *Config) { c.Store = store })
	h := b.Handler()

	store.fail("ClaimKey", errors.New("claim failed for "+tokenMain))
	rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k1"), postBody)
	if p := wantProblem(t, rec, http.StatusInternalServerError, ClassTransient); detailOf(p) != detailStore {
		t.Fatalf("detail %q", detailOf(p))
	}
	store.fail("ClaimKey", nil)

	unknown := KeyState(7)
	store.claimAs(&KeyClaim{State: unknown})
	wantProblem(t, do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k2"), postBody),
		http.StatusInternalServerError, ClassTransient)
	answered := KeyAnswered
	store.claimAs(&KeyClaim{State: answered, Answer: StoredAnswer{Status: http.StatusCreated, Body: []byte("[1]")}})
	wantProblem(t, do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k3"), postBody),
		http.StatusInternalServerError, ClassTransient)
	store.claimAs(&KeyClaim{State: answered, Answer: StoredAnswer{Status: http.StatusOK,
		Body: []byte(`{"message_id":"m1","replayed":false}`)}})
	wantProblem(t, do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k3"), postBody),
		http.StatusInternalServerError, ClassTransient)
	store.claimAs(nil)

	store.fail("SaveKey", errors.New("save failed"))
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k4"), postBody); rec.Code != http.StatusCreated {
		t.Fatalf("a failed SaveKey answered %d", rec.Code)
	}
	store.fail("SaveKey", nil)
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k4"), postBody); decodeJSON(t,
		rec.Body.Bytes())["replayed"] != false || m.count("PostMessage") != 2 {
		t.Fatalf("after a failed SaveKey the retry answered %s", rec.Body)
	}

	store.fail("ReleaseKey", errors.New("release failed"))
	do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k5"), "{}")
	store.fail("ReleaseKey", nil)

	store.fail("FindEvent", errors.New("find failed"))
	wantProblem(t, do(t, h, http.MethodPost, "/v1/answers", tokenMain, key("k6"), answerBody("e1")),
		http.StatusInternalServerError, ClassTransient)
	store.fail("FindEvent", nil)

	store.fail("EventsAfter", errors.New("events failed"))
	wantProblem(t, do(t, h, http.MethodGet, "/v1/events", tokenMain, nil, ""), http.StatusInternalServerError,
		ClassTransient)
	store.fail("EventsAfter", nil)

	store.fail("AppendEvent", errors.New("append failed"))
	if err := b.Press(context.Background(), "main", Press{MessageID: "m1", Data: "d",
		User: Person{ExternalId: "u", DisplayName: "U"}}); err == nil || !strings.Contains(err.Error(), "append failed") {
		t.Fatalf("Press with a failing store = %v", err)
	}
	store.fail("AppendEvent", nil)

	log := logs.String()
	for _, want := range []string{"claim failed for [redacted]", "save failed", "release failed", "find failed",
		"events failed", `msg="bridge: the store failed"`, "cannot store the answer of an Idempotency-Key",
		"cannot release an Idempotency-Key", "cannot be sent again: it is not the JSON of the operation's answer",
		"cannot be sent again: api/bridge.yaml declares no 200 answer of postMessage"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q", want)
		}
	}
	if strings.Contains(log, tokenMain) {
		t.Errorf("the log carries the token: %s", log)
	}
}

func TestStoredEventThatIsNotJSON(t *testing.T) {
	store := newFailingStore()
	b, m, clk, _ := newTestBridge(t, func(c *Config) { c.Store = store })
	if _, err := store.AppendEvent(context.Background(), "main", StoredEvent{ID: "e1", Type: EventTypePress,
		Body: []byte("not json"), Until: clk.Now().Add(time.Hour)}, clk.Now()); err != nil {
		t.Fatal(err)
	}
	wantProblem(t, do(t, b.Handler(), http.MethodPost, "/v1/answers", tokenMain, key("k1"), answerBody("e1")),
		http.StatusInternalServerError, ClassTransient)
	if m.count("AnswerEvent") != 0 {
		t.Fatal("the messenger was called")
	}
}

func TestRequestWithoutBody(t *testing.T) {
	b, _, _, _ := newTestBridge(t, nil)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/channels/alerts/check", nil)
	r.Body = nil
	r.Header.Set("Authorization", "Bearer "+tokenMain)
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("a request without a body answered %d", rec.Code)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("the client went away") }

func TestUnreadableBody(t *testing.T) {
	b, _, _, _ := newTestBridge(t, nil)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/messages/m1", failingReader{})
	r.Header.Set("Authorization", "Bearer "+tokenMain)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, r)
	if p := wantProblem(t, rec, http.StatusBadRequest, ClassInvalid); detailOf(p) != "Reading the request body failed." {
		t.Fatalf("detail %q", detailOf(p))
	}
}

// withLayout is a request body with a "layout" added.
func withLayout(body, layout string) string {
	return strings.TrimSuffix(body, "}") + `,"layout":` + layout + "}"
}

func TestMessengerReceivesLayout(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	h := b.Handler()
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k1"), withLayout(postBody, layoutJSON)); rec.Code != http.StatusCreated {
		t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withLayout(editBody, layoutJSON)); rec.Code != http.StatusOK {
		t.Fatalf("edit answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k2"), postBody); rec.Code != http.StatusCreated {
		t.Fatalf("post without layout answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, editBody); rec.Code != http.StatusOK {
		t.Fatalf("edit without layout answered %d: %s", rec.Code, rec.Body)
	}
	var want Layout
	if err := json.Unmarshal([]byte(layoutJSON), &want); err != nil {
		t.Fatal(err)
	}
	calls := m.recorded()
	if len(calls) != 4 {
		t.Fatalf("the messenger got %d calls, want 4", len(calls))
	}
	for i, c := range calls {
		var got *Layout
		switch in := c.in.(type) {
		case MessageInput:
			got = in.Layout
		case MessageContent:
			got = in.Layout
		default:
			t.Fatalf("call %d: unexpected input %T", i, c.in)
		}
		if i < 2 {
			if got == nil || !reflect.DeepEqual(*got, want) {
				t.Fatalf("call %d (%s): layout = %+v, want %+v", i, c.method, got, want)
			}
		} else if got != nil {
			t.Fatalf("call %d (%s): layout = %+v, want nil", i, c.method, got)
		}
	}
	l := calls[0].in.(MessageInput).Layout
	if l.Owner == nil || l.Owner.Ref == nil || *l.Owner.Ref != "a1" || l.Assignees[0].Ref != nil ||
		l.Alerts == nil || l.Alerts.Total != 3 || l.Status.Key != LayoutStatusKeyFiring {
		t.Fatalf("layout decoded wrongly: %+v", l)
	}
}

// withOrder is a layout with an "order" added.
func withOrder(layout, order string) string {
	return strings.TrimSuffix(layout, "}") + `,"order":` + order + "}"
}

func TestMessengerReceivesLayoutOrder(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	h := b.Handler()
	// The Alert list first, the text in the middle and the key labels last both hidden: a hidden block is empty and
	// keeps its place in order.
	hidden := strings.Replace(layoutJSON, `"labels":[{"key":"service","value":"api"}]`, `"labels":[]`, 1)
	hidden = strings.Replace(hidden, `"description":"5xx above 5%"`, `"description":""`, 1)
	layout := withOrder(hidden, `["alerts","text","fields","labels"]`)
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k1"), withLayout(postBody, layout)); rec.Code != http.StatusCreated {
		t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withLayout(editBody, layout)); rec.Code != http.StatusOK {
		t.Fatalf("edit answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k2"), withLayout(postBody, layoutJSON)); rec.Code != http.StatusCreated {
		t.Fatalf("post without order answered %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withLayout(editBody, layoutJSON)); rec.Code != http.StatusOK {
		t.Fatalf("edit without order answered %d: %s", rec.Code, rec.Body)
	}
	wantOrder := []LayoutBlock{LayoutBlockLayoutBlockAlerts, LayoutBlockLayoutBlockText, LayoutBlockLayoutBlockFields,
		LayoutBlockLayoutBlockLabels}
	var want Layout
	if err := json.Unmarshal([]byte(layout), &want); err != nil {
		t.Fatal(err)
	}
	calls := m.recorded()
	if len(calls) != 4 {
		t.Fatalf("the messenger got %d calls, want 4", len(calls))
	}
	for i, c := range calls {
		var got *Layout
		switch in := c.in.(type) {
		case MessageInput:
			got = in.Layout
		case MessageContent:
			got = in.Layout
		default:
			t.Fatalf("call %d: unexpected input %T", i, c.in)
		}
		if got == nil {
			t.Fatalf("call %d (%s): no layout", i, c.method)
		}
		if i >= 2 {
			if got.Order != nil {
				t.Fatalf("call %d (%s): order = %v, want nil", i, c.method, *got.Order)
			}
			continue
		}
		if got.Order == nil || !slices.Equal(*got.Order, wantOrder) {
			t.Fatalf("call %d (%s): order = %v, want %v", i, c.method, got.Order, wantOrder)
		}
		if !reflect.DeepEqual(*got, want) || len(got.Labels) != 0 || got.Summary != "" || got.Description != "" ||
			len(got.Fields) == 0 || got.Alerts == nil {
			t.Fatalf("call %d (%s): layout = %+v, want %+v", i, c.method, got, want)
		}
	}
}

// An order that names another block, or not each of the four once, does not match the specification: the layout is
// dropped as any layout that does not match it, and the messenger never sees that order.
func TestLayoutWithInvalidOrderNeverReachesMessenger(t *testing.T) {
	b, m, _, logs := newTestBridge(t, nil)
	layout := withOrder(layoutJSON, `["alerts","fields","text","notes"]`)
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), withLayout(postBody, layout)); rec.Code != http.StatusCreated {
		t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
	}
	if in := m.recorded()[0].in.(MessageInput); in.Layout != nil || in.Body != "b" {
		t.Fatalf("the messenger got layout %+v, body %q", in.Layout, in.Body)
	}
	if log := logs.String(); !strings.Contains(log, "layout dropped") || !strings.Contains(log, "/layout/order/3") {
		t.Fatalf("the warning does not say where: %s", log)
	}
}

func TestInvalidLayoutIsDropped(t *testing.T) {
	for name, layout := range map[string]string{
		"not an object":          `"x"`,
		"missing number":         strings.Replace(layoutJSON, `"number":42,`, "", 1),
		"unknown status":         strings.Replace(layoutJSON, `"firing"`, `"burning"`, 1),
		"bad ref":                strings.Replace(layoutJSON, `"ref":"a1"`, `"ref":"A 1"`, 1),
		"link without url":       strings.Replace(layoutJSON, `"url":"https://muster.example.org/alert-groups/1"`, `"u":1`, 1),
		"alerts without total":   strings.Replace(layoutJSON, `"total":3,`, "", 1),
		"unknown block in order": withOrder(layoutJSON, `["alerts","fields","text","notes"]`),
		"order of three blocks":  withOrder(layoutJSON, `["alerts","fields","text"]`),
		"block twice in order":   withOrder(layoutJSON, `["alerts","fields","text","text"]`),
		"order not a list":       withOrder(layoutJSON, `"alerts"`),
	} {
		t.Run(name, func(t *testing.T) {
			b, m, _, logs := newTestBridge(t, nil)
			h := b.Handler()
			if rec := do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k1"), withLayout(postBody, layout)); rec.Code != http.StatusCreated {
				t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
			}
			if rec := do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withLayout(editBody, layout)); rec.Code != http.StatusOK {
				t.Fatalf("edit answered %d: %s", rec.Code, rec.Body)
			}
			calls := m.recorded()
			if len(calls) != 2 {
				t.Fatalf("the messenger got %d calls, want 2", len(calls))
			}
			if in := calls[0].in.(MessageInput); in.Layout != nil || in.Body != "b" {
				t.Fatalf("post got layout %+v, body %q", in.Layout, in.Body)
			}
			if in := calls[1].in.(MessageContent); in.Layout != nil || in.Body != "b" {
				t.Fatalf("edit got layout %+v, body %q", in.Layout, in.Body)
			}
			log := logs.String()
			if n := strings.Count(log, "layout dropped"); n != 2 {
				t.Fatalf("%d warnings, want 2: %s", n, log)
			}
			if strings.Contains(log, "HighErrorRate") || strings.Contains(log, "5xx above") {
				t.Fatalf("the warning carries the content: %s", log)
			}
		})
	}
}

func TestInvalidBodyWithLayoutIsRefused(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	h := b.Handler()
	bad := strings.Replace(postBody, `"status":"firing"`, `"status":"burning"`, 1)
	badEdit := strings.Replace(editBody, `"status":"acknowledged"`, `"status":"burning"`, 1)
	for _, layout := range []string{layoutJSON, `"x"`} {
		wantProblem(t, do(t, h, http.MethodPost, "/v1/messages", tokenMain, key("k1"), withLayout(bad, layout)),
			http.StatusBadRequest, ClassInvalid)
		wantProblem(t, do(t, h, http.MethodPatch, "/v1/messages/m1", tokenMain, nil, withLayout(badEdit, layout)),
			http.StatusBadRequest, ClassInvalid)
	}
	if n := len(m.recorded()); n != 0 {
		t.Fatalf("the messenger was called %d times", n)
	}
}

func TestAcceptsLargeEscapedRequest(t *testing.T) {
	b, m, _, _ := newTestBridge(t, func(c *Config) { c.Limits.MaxBodyLength = 100000 })
	pad := strings.Repeat(`\u003c`, 100000)
	body := strings.Replace(postBody, `"body":"b"`, `"body":"`+pad+`"`, 1)
	layout := strings.Replace(layoutJSON, `"description":"5xx above 5%"`, `"description":"`+pad+`"`, 1)
	body = withLayout(body, layout)
	body += strings.Repeat(" ", 2_500_000-len(body))
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), body); rec.Code != http.StatusCreated {
		t.Fatalf("a request of %d bytes answered %d: %.300s", len(body), rec.Code, rec.Body)
	}
	if m.count("PostMessage") != 1 {
		t.Fatal("the messenger was not called")
	}
}

func TestInvalidLayoutKeyInAnyCaseIsDropped(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	body := strings.TrimSuffix(postBody, "}") + `,"Layout":{"number":"x"}}`
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), body); rec.Code != http.StatusCreated {
		t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
	}
	if in := m.recorded()[0].in.(MessageInput); in.Layout != nil {
		t.Fatalf("the messenger got layout %+v", in.Layout)
	}
}

func TestValidLayoutSurvivesStrayLayoutKey(t *testing.T) {
	b, m, _, _ := newTestBridge(t, nil)
	body := withLayout(postBody, layoutJSON)
	body = strings.TrimSuffix(body, "}") + `,"Layout":{"number":"x"}}`
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), body); rec.Code != http.StatusCreated {
		t.Fatalf("post answered %d: %s", rec.Code, rec.Body)
	}
	var want Layout
	if err := json.Unmarshal([]byte(layoutJSON), &want); err != nil {
		t.Fatal(err)
	}
	if got := m.recorded()[0].in.(MessageInput).Layout; got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("layout = %+v, want %+v", got, want)
	}
}

// A body whose group or everyone entry arrives at a bridge that declared neither is never refused for its kind.
func TestAcceptsEveryMentionKindWhateverIsDeclared(t *testing.T) {
	mentions := `"mentions":[` +
		`{"ref":"u1","external_id":"u-alice","display_name":"Alice Smith"},` +
		`{"ref":"u2","external_id":"u-bob","display_name":"Bob","kind":"user"},` +
		`{"ref":"g1","external_id":"payments_team","display_name":"payments_team","kind":"group"},` +
		`{"ref":"e1","external_id":"here","display_name":"here","kind":"everyone"}]`
	body := strings.Replace(withBody(postBody, `[@Alice Smith](muster-mention:u1) [@payments\_team](muster-mention:g1) `+
		`[@here](muster-mention:e1)`), `"mentions":[]`, mentions, 1)
	reply := strings.Replace(withBody(replyBody, `[@payments\_team](muster-mention:g1)`), `"mentions":[]`, mentions, 1)
	for _, declared := range []bool{false, true} {
		t.Run(fmt.Sprintf("declared %v", declared), func(t *testing.T) {
			b, m, _, _ := newTestBridge(t, func(c *Config) {
				c.GroupMentions = declared
				if declared {
					c.EveryoneMentions = []string{"here"}
				}
			})
			if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), body); rec.Code != http.StatusCreated {
				t.Fatalf("postMessage answered %d: %s", rec.Code, rec.Body)
			}
			if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages/m1/thread-replies", tokenMain, key("k2"), reply); rec.Code != http.StatusCreated {
				t.Fatalf("replyInThread answered %d: %s", rec.Code, rec.Body)
			}
			calls := m.recorded()
			if len(calls) != 2 {
				t.Fatalf("calls = %d, want 2", len(calls))
			}
			in := calls[0].in.(MessageInput)
			if len(in.Mentions) != 4 || in.Mentions[0].Kind != nil || *in.Mentions[2].Kind != MentionKindMentionKindGroup ||
				*in.Mentions[3].Kind != MentionKindMentionKindEveryone {
				t.Fatalf("the Messenger got %+v", in.Mentions)
			}
			out := b.ReplaceMentions(in.Body, in.Mentions, func(m Mention) string { return "<" + string(*m.Kind) + ">" })
			if !strings.HasPrefix(out, `<user>`) {
				t.Fatalf("rendered %q", out)
			}
			wantTail := `@payments\_team @here`
			if declared {
				wantTail = `<group> <everyone>`
			}
			if !strings.HasSuffix(out, wantTail) {
				t.Fatalf("rendered %q, want it to end with %q", out, wantTail)
			}
		})
	}
}

func TestRefusesAnUnknownMentionKind(t *testing.T) {
	b, _, _, _ := newTestBridge(t, nil)
	body := strings.Replace(postBody, `"mentions":[]`,
		`"mentions":[{"ref":"x1","external_id":"a","display_name":"a","kind":"team"}]`, 1)
	if rec := do(t, b.Handler(), http.MethodPost, "/v1/messages", tokenMain, key("k1"), body); rec.Code != http.StatusBadRequest {
		t.Fatalf("a kind outside the specification answered %d", rec.Code)
	}
}

func TestEditThreadReplyAddressAndContent(t *testing.T) {
	b, m, _, _ := newTestBridge(t, func(c *Config) {
		c.Capabilities = Capabilities{EditThreadReplies: new(true)}
	})
	h := b.Handler()
	const path = "/v1/thread-replies/r%2F%252F%20%E2%9C%85"
	payload := withLayout(replyEditBody, `{"blocks":`+profileBlocks+`}`)
	for range 2 {
		rec := do(t, h, http.MethodPatch, path, tokenOther, nil, payload)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"truncated":false}` {
			t.Fatalf("repeated edit answered %d %s", rec.Code, rec.Body)
		}
	}
	for _, bad := range []string{
		strings.Replace(replyEditBody, `"channel_id":"alerts",`, "", 1),
		strings.Replace(replyEditBody, `"message_id":"m1",`, "", 1),
		strings.Replace(replyEditBody, `"thread_ref":"t-m1"`, `"thread_ref":null`, 1),
		strings.Replace(replyEditBody, `"buttons":[]`, `"buttons":[],"notify":false`, 1),
		strings.Replace(replyEditBody, `"buttons":[]`, `"buttons":[],"mentions":[]`, 1),
		withBody(replyEditBody, "[@user](muster-mention:u1)"),
		withButtons(replyEditBody, 1, "a"),
	} {
		rec := do(t, h, http.MethodPatch, path, tokenOther, nil, withLayout(bad, `"broken"`))
		wantProblem(t, rec, http.StatusBadRequest, ClassInvalid)
	}
	long := "/v1/thread-replies/" + strings.Repeat("a", 513)
	wantProblem(t, do(t, h, http.MethodPatch, long, tokenOther, nil, replyEditBody), http.StatusBadRequest, ClassInvalid)
	calls := m.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	for _, call := range calls {
		in := call.in.(ThreadReplyEditInput)
		if call.bot != "other" || call.method != "EditThreadReply" || call.id != "r/%2F ✅" || call.key != "" ||
			in.ChannelId != "alerts" || in.MessageId != "m1" || in.ThreadRef != "t-m1" || in.Body != "b" ||
			in.Buttons == nil || len(in.Buttons) != 0 || in.Layout != nil {
			t.Fatalf("wrong reply or content: %+v", call)
		}
	}
}

func TestEditThreadReplyDropsMentionLayout(t *testing.T) {
	b, m, _, _ := newTestBridge(t, enableProfiles)
	layout := `{"blocks":[{"id":"a","kind":"text","format":"plain","fallback":"[@user](muster-mention:u1)"}]}`
	rec := do(t, b.Handler(), http.MethodPatch, replyEditPath, tokenMain, nil, withLayout(replyEditBody, layout))
	if rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body)
	}
	if in := m.recorded()[0].in.(ThreadReplyEditInput); in.Body != "b" || in.Layout != nil {
		t.Fatalf("edit = %+v", in)
	}
}

func TestChannelBlocksNeverApplyToPages(t *testing.T) {
	b, m, _, _ := newTestBridge(t, enableProfiles)
	for _, row := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/direct-messages", pageBody},
		{http.MethodPut, "/v1/direct-messages/d1", pageEditBody},
	} {
		for _, field := range []string{`"blocks":` + profileBlocks, `"show_number":false`, `"show_status_word":false`} {
			body := strings.Replace(row.body, `"layout":{`, `"layout":{`+field+",", 1)
			wantProblem(t, do(t, b.Handler(), row.method, row.path, tokenMain, key("page"), body), http.StatusBadRequest, ClassInvalid)
		}
	}
	if calls := m.recorded(); len(calls) != 0 {
		t.Fatalf("dispatched a Page with channel fields: %+v", calls)
	}
}

type profileClient struct {
	base  string
	token string
}

func (c profileClient) request(t *testing.T, method, path, requestKey, body string, status int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, c.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if requestKey != "" {
		req.Header.Set("Idempotency-Key", requestKey)
	}
	client := http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Fatalf("%s %s: got %d %s, want %d", method, path, resp.StatusCode, data, status)
	}
	return data
}

func TestExpiredReplyEditHTTP(t *testing.T) {
	b, m, _, _ := newTestBridge(t, enableProfiles)
	m.err = GoneError("Reply is too old.", ReasonEditWindowClosed)
	srv := httptest.NewServer(b.Handler())
	defer srv.Close()
	client := profileClient{base: srv.URL, token: tokenMain}
	data := client.request(t, http.MethodPatch, replyEditPath, "", replyEditBody, http.StatusNotFound)
	t.Logf("PATCH %s: 404 %s", replyEditPath, data)
	want := map[string]any{"class": "gone", "status": float64(404), "reason": "edit_window_closed", "title": "Gone", "detail": "Reply is too old."}
	if !reflect.DeepEqual(decodeJSON(t, data), want) || len(m.recorded()) != 1 || m.count("EditThreadReply") != 1 {
		t.Fatalf("unexpected refusal or replacement: %s, calls %+v", data, m.recorded())
	}
}

// make conformance starts the example and runs this check after the matching checker has finished.
func TestProfileMinimal(t *testing.T) {
	mode := os.Getenv("MUSTER_TEST_MINIMAL")
	switch mode {
	case "":
		t.Skip("make conformance supplies the running minimal example")
	case "minimal-all", "minimal-thread-messages", "minimal-blocks", "minimal-editor":
	default:
		t.Fatalf("unknown example mode %q", mode)
	}
	address := os.Getenv("MUSTER_TEST_ADDR")
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "localhost" && !net.ParseIP(host).IsLoopback() {
		t.Fatal("the conformance example must listen on loopback")
	}
	dir, err := os.OpenRoot(os.Getenv("MUSTER_TEST_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	token, err := dir.ReadFile("token")
	if err != nil {
		t.Fatal(err)
	}
	client := profileClient{base: "http://" + address, token: strings.TrimSpace(string(token))}
	send := client.request
	all := mode == "minimal-all"
	blocks, editor := all || mode == "minimal-blocks", all || mode == "minimal-editor"
	info := decodeJSON(t, send(t, http.MethodGet, "/v1/info", "", "", http.StatusOK))
	caps := info["capabilities"].(map[string]any)
	if (caps["structured_blocks"] == true) != blocks || (caps["edit_thread_replies"] == true) != editor || (caps["delete"] != nil) != all {
		t.Fatalf("%s capabilities %v", mode, caps)
	}

	// The earlier envelope still works. A structured edit uses the composed title once and
	// retains the middle fallback. A damaged layout selects the complete body instead.
	post := send(t, http.MethodPost, "/v1/messages", "old-v1", withBody(postBody, "legacy-body"), http.StatusCreated)
	root := decodeJSON(t, post)["message_id"].(string)
	path := "/v1/messages/" + url.PathEscape(root)
	const ordered = "a: 1\n\n**B**\n\nc: 3"
	edit := strings.Replace(withBody(editBody, ordered), "#42 HighErrorRate", "Custom", 1)
	send(t, http.MethodPatch, path, "", withLayout(edit, `{"show_number":false,"show_status_word":false,"blocks":`+profileBlocks+`}`), http.StatusOK)
	reply := withLayout(withBody(replyBody, "whole-reply"), `{"blocks":`+damagedBlocks+`}`)
	if all {
		reply = withButtons(reply, 1, "before")
	}
	first := decodeJSON(t, send(t, http.MethodPost, path+"/thread-replies", "reply-1", reply, http.StatusCreated))
	id, ref := first["message_id"].(string), first["thread_ref"].(string)
	sibling := decodeJSON(t, send(t, http.MethodPost, path+"/thread-replies", "reply-2", reply, http.StatusCreated))["message_id"].(string)
	if id == sibling || id == root || ref == "" {
		t.Fatalf("invalid reply identity %q, sibling %q, root %q, ref %q", id, sibling, root, ref)
	}
	patch := "/v1/thread-replies/" + url.PathEscape(id)
	payloadFor := func(channel, parent, thread string) string {
		return withLayout(string(mustMarshal(ThreadReplyEditInput{
			ChannelId: channel, MessageId: parent, ThreadRef: thread, Body: ordered, Buttons: []Button{},
		})), `{"blocks":`+profileBlocks+`}`)
	}
	payload := payloadFor("alerts", root, ref)
	wantRefusal := func(target, body string, status int, class string) {
		t.Helper()
		problem := decodeJSON(t, send(t, http.MethodPatch, target, "", body, status))
		if problem["class"] != class {
			t.Fatalf("wrong problem for %s: %v", target, problem)
		}
	}
	press := func(message string, status int) {
		t.Helper()
		send(t, http.MethodPost, "/demo/press", "", fmt.Sprintf(`{"message_id":%q,"user":"alice"}`, message), status)
	}
	wantRefusal("/v1/messages/"+url.PathEscape(id), editBody, http.StatusBadRequest, "invalid")
	if editor {
		wantRefusal("/v1/thread-replies/"+url.PathEscape(root), payload, http.StatusBadRequest, "invalid")
		wantRefusal("/v1/thread-replies/unknown", payload, http.StatusBadRequest, "invalid")
		wantRefusal(patch, payloadFor("nobot", root, ref), http.StatusForbidden, "forbidden")
		wantRefusal(patch, payloadFor("ops", root, ref), http.StatusBadRequest, "invalid")
		wantRefusal(patch, payloadFor("alerts", sibling, ref), http.StatusBadRequest, "invalid")
		wantRefusal(patch, payloadFor("alerts", root, "wrong"), http.StatusBadRequest, "invalid")
		if all {
			press(id, http.StatusNoContent)
		}
		for range 2 {
			send(t, http.MethodPatch, patch, "", payload, http.StatusOK)
		}
	} else {
		wantRefusal(patch, payload, http.StatusNotFound, "invalid")
	}
	if all {
		press(id, http.StatusBadRequest)
		press(sibling, http.StatusNoContent)
		send(t, http.MethodDelete, "/v1/messages/"+url.PathEscape(sibling), "", "", http.StatusNoContent)
		wantRefusal("/v1/thread-replies/"+url.PathEscape(sibling), payload, http.StatusNotFound, "gone")
		send(t, http.MethodDelete, path, "", "", http.StatusNoContent)
		wantRefusal(patch, payload, http.StatusNotFound, "gone")
	}
	log, err := dir.ReadFile(mode + "-example.log")
	if err != nil {
		t.Fatal(err)
	}
	var edits int
	for _, line := range strings.Split(string(log), "\n") {
		if strings.Contains(line, "minimal: thread reply edited") && strings.Contains(line, "message_id="+id+" ") {
			edits++
			if !strings.Contains(line, fmt.Sprintf("notify=false blocks=%t body=%q", blocks, ordered)) {
				t.Fatalf("wrong edited content: %s", line)
			}
		}
	}
	if (editor && edits != 2) || (!editor && edits != 0) ||
		!strings.Contains(string(log), "body=legacy-body ") ||
		!strings.Contains(string(log), fmt.Sprintf("title=Custom blocks=%t body=%q", blocks, ordered)) ||
		!strings.Contains(string(log), "blocks=false body=whole-reply ") {
		t.Fatalf("%s: unexpected display or edit count (%d)", mode, edits)
	}
}
