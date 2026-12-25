// SPDX-License-Identifier: MIT
// Copyright The Muster Authors

package bridge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	bridge "github.com/muster-io/muster-bridge-go"
)

// notebook is a messenger that keeps the bot's messages in memory: a whole Messenger in a few lines.
type notebook struct {
	mu       sync.Mutex
	messages []bridge.MessageInput
}

func (n *notebook) PostMessage(_ context.Context, _ string, in bridge.MessageInput) (bridge.MessagePosted, error) {
	if in.ChannelId != "alerts" {
		return bridge.MessagePosted{}, bridge.ForbiddenError("The bot has not joined this channel.")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.messages = append(n.messages, in)
	return bridge.MessagePosted{MessageId: "n" + strconv.Itoa(len(n.messages))}, nil
}

func (n *notebook) EditMessage(_ context.Context, _, id string, in bridge.MessageContent) (bridge.MessageEdited,
	error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	i, err := strconv.Atoi(strings.TrimPrefix(id, "n"))
	if err != nil || i < 1 || i > len(n.messages) {
		return bridge.MessageEdited{}, bridge.GoneError("That message is gone.")
	}
	n.messages[i-1].Title, n.messages[i-1].Body = in.Title, in.Body
	return bridge.MessageEdited{}, nil
}

func (n *notebook) ReplyInThread(_ context.Context, _, id string, _ bridge.ThreadReplyInput) (bridge.ThreadReplyPosted,
	error) {
	return bridge.ThreadReplyPosted{MessageId: id + "-reply", ThreadRef: id}, nil
}

func (n *notebook) CheckChannel(_ context.Context, _, channelID string) (string, error) {
	if channelID != "alerts" {
		return "", bridge.ForbiddenError("The bot has not joined this channel.")
	}
	return "Alerts", nil
}

func (n *notebook) AnswerEvent(context.Context, string, bridge.ReportedEvent, string) (bridge.AnswerShownShownAs,
	error) {
	return bridge.AnswerShownShownAsThread, nil
}

// newNotebookBridge is a bridge with one bot, main, whose token is example-token.
func newNotebookBridge(m bridge.Messenger) *bridge.Bridge {
	b, err := bridge.New(bridge.Config{
		Name:          "notebook-bridge",
		Version:       "1.0.0",
		MessengerName: "Notebook",
		Bots:          []bridge.Bot{{Name: "main", Token: "example-token"}},
		Limits:        bridge.Limits{MaxBodyLength: 4000},
		Capabilities: bridge.Capabilities{Buttons: &bridge.Capabilities_Buttons{MaxPerMessage: 5, MaxPerRow: 5,
			DataMaxBytes: 64, Styles: []bridge.ButtonStyle{bridge.ButtonStylePrimary}}},
		Logger: slog.New(slog.DiscardHandler),
	}, m)
	if err != nil {
		panic(err)
	}
	return b
}

// get is the answer of the handler to a GET of path with the token, as Muster sends it.
func get(h http.Handler, path, token string) *http.Response {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

// pollTypes polls the events of the bot main and returns their types.
func pollTypes(b *bridge.Bridge) []string {
	res := get(b.Handler(), "/v1/events?wait=0", "example-token")
	defer res.Body.Close()
	var batch struct {
		Events []struct {
			Type      string `json:"type"`
			MessageID string `json:"message_id"`
		} `json:"events"`
	}
	if err := json.NewDecoder(res.Body).Decode(&batch); err != nil {
		panic(err)
	}
	types := []string{}
	for _, ev := range batch.Events {
		types = append(types, strings.TrimSuffix(ev.Type+" "+ev.MessageID, " "))
	}
	return types
}

// A bridge is a Config, a Messenger and the handler that serves them to Muster.
func Example() {
	b := newNotebookBridge(&notebook{})
	defer func() { _ = b.Close(context.Background()) }()

	res := get(b.Handler(), "/v1/info", "example-token")
	defer res.Body.Close()
	var info bridge.Info
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		panic(err)
	}
	fmt.Println(res.StatusCode, info.ProtocolVersion, info.UserLookup, info.EventDelivery)
	// Output: 200 1 none [poll push]
}

// The handler mounted under a path prefix: Muster's Bridge Connection then has the base URL
// https://bridge.example.org/bridge.
func ExampleBridge_Handler() {
	b := newNotebookBridge(&notebook{})
	defer func() { _ = b.Close(context.Background()) }()

	mux := http.NewServeMux()
	mux.Handle("/bridge/", http.StripPrefix("/bridge", b.Handler()))

	for _, token := range []string{"example-token", "wrong-token"} {
		res := get(mux, "/bridge/v1/info", token)
		_ = res.Body.Close()
		fmt.Println(token, res.StatusCode)
	}
	// Output:
	// example-token 200
	// wrong-token 401
}

// A press is reported once the messenger has told the bridge about it; Muster then polls it, or the bridge pushes it.
func ExampleBridge_Press() {
	b := newNotebookBridge(&notebook{})
	defer func() { _ = b.Close(context.Background()) }()

	alice := bridge.Person{ExternalId: "U1", DisplayName: "Alice Smith"}
	press := bridge.Press{UpdateID: "callback-17", MessageID: "n1", User: alice, Data: "ack"}
	for range 2 {
		// The messenger delivered the update twice; it is queued once.
		if err := b.Press(context.Background(), "main", press); err != nil {
			panic(err)
		}
	}
	fmt.Println(pollTypes(b))
	// Output: [press n1]
}

// A direct message is an Account link token when its whole text is one, after an optional /start; any other is
// ignored.
func ExampleBridge_DirectMessage() {
	b := newNotebookBridge(&notebook{})
	defer func() { _ = b.Close(context.Background()) }()

	alice := bridge.Person{ExternalId: "U1", DisplayName: "Alice Smith"}
	for _, text := range []string{"/start " + strings.Repeat("A", 43), "hello"} {
		if err := b.DirectMessage(context.Background(), "main", bridge.DirectMessage{User: alice, Text: text}); err != nil {
			panic(err)
		}
	}
	fmt.Println(pollTypes(b))
	// Output: [account_link]
}

func ExampleReplaceMentions() {
	body := `[@Alice Smith](muster-mention:a1) acknowledged; [@Bob \[ops\]](muster-mention:b2) is next.`
	mentions := []bridge.Mention{{Ref: "a1", ExternalId: "U1", DisplayName: "Alice Smith"}}

	// A bridge with native_mentions writes the messenger's own mention.
	fmt.Println(bridge.ReplaceMentions(body, mentions, func(m bridge.Mention) string { return "@" + m.ExternalId }))
	// Output: @U1 acknowledged; @Bob \[ops\] is next.
}

// A bridge declares the group mentions and the mentions of everyone in the chat that its messenger has. Muster then
// sends them as entries of mentions with a kind: a group's name stands in external_id, and for everyone the symbolic
// name. Bridge.ReplaceMentions shows an entry of a kind the bridge did not declare as the marker's link text, and never
// refuses it.
func Example_groupMentions() {
	n := &notebook{}
	b, err := bridge.New(bridge.Config{
		Name:             "notebook-bridge",
		Version:          "1.0.0",
		MessengerName:    "Notebook",
		Bots:             []bridge.Bot{{Name: "main", Token: "example-token"}},
		Limits:           bridge.Limits{MaxBodyLength: 4000},
		GroupMentions:    true,
		EveryoneMentions: []string{"here"},
		Logger:           slog.New(slog.DiscardHandler),
	}, n)
	if err != nil {
		panic(err)
	}
	defer func() { _ = b.Close(context.Background()) }()

	body := `{"channel_id":"alerts","kind":"root","status":"firing","color":"#d32f2f","emoji":"x",` +
		`"title":"#7 QueueBacklog","link":{"url":"https://muster.example.org/alert-groups/7","label":"Open in Muster"},` +
		`"body":"[@Alice](muster-mention:m1) [@payments\\_team](muster-mention:m2) [@here](muster-mention:m3) ` +
		`[@channel](muster-mention:m4)","buttons":[],"notify":true,"mentions":[` +
		`{"ref":"m1","external_id":"U1","display_name":"Alice"},` +
		`{"ref":"m2","external_id":"payments_team","display_name":"payments_team","kind":"group"},` +
		`{"ref":"m3","external_id":"here","display_name":"here","kind":"everyone"},` +
		`{"ref":"m4","external_id":"channel","display_name":"channel","kind":"everyone"}]}`
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer example-token")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "k1")
	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)
	fmt.Println(w.Code)

	in := n.messages[0]
	fmt.Println(b.ReplaceMentions(in.Body, in.Mentions, func(m bridge.Mention) string {
		switch *m.Kind {
		case bridge.MentionKindMentionKindGroup:
			return "<!subteam:" + m.ExternalId + ">"
		case bridge.MentionKindMentionKindEveryone:
			return "<!" + m.ExternalId + ">"
		case bridge.MentionKindMentionKindUser:
		}
		return "<@" + m.ExternalId + ">"
	}))
	// Output:
	// 201
	// <@U1> <!subteam:payments_team> <!here> @channel
}

// inkNotebook refuses every edit, as a messenger does for messages older than its edit window.
type inkNotebook struct{ *notebook }

func (inkNotebook) EditMessage(context.Context, string, string, bridge.MessageContent) (bridge.MessageEdited, error) {
	return bridge.MessageEdited{}, bridge.GoneError("Messages older than 48 hours cannot be edited.",
		bridge.ReasonEditWindowClosed)
}

// A Messenger answers a class of the protocol with an *Error; Muster then posts a new Root message instead of editing.
func ExampleGoneError() {
	b := newNotebookBridge(inkNotebook{&notebook{}})
	defer func() { _ = b.Close(context.Background()) }()

	body := `{"status":"acknowledged","color":"#f9a825","emoji":"👀","title":"Disk full","body":"",` +
		`"link":{"url":"https://muster.example.org/g/1","label":"Muster"},"buttons":[]}`
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPatch, "/v1/messages/n1",
		strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer example-token")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)

	var p bridge.Problem
	if err := json.NewDecoder(w.Body).Decode(&p); err != nil {
		panic(err)
	}
	fmt.Println(w.Code, *p.Class, *p.Reason, *p.Detail)
	// Output: 404 gone edit_window_closed Messages older than 48 hours cannot be edited.
}

// A Store implementation follows the memory store: a key is claimed while its request runs, then holds its answer.
// Only the holder of a claim, named by its ID, saves or releases it.
func ExampleNewMemoryStore() {
	ctx := context.Background()
	store := bridge.NewMemoryStore()
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

	claim, _ := store.ClaimKey(ctx, "main", "key-1", now, now.Add(2*time.Minute))
	fmt.Println(claim.State == bridge.KeyClaimed)
	running, _ := store.ClaimKey(ctx, "main", "key-1", now, now.Add(2*time.Minute))
	fmt.Println(running.State == bridge.KeyRunning)

	answer := bridge.StoredAnswer{Status: http.StatusCreated, Body: []byte(`{"message_id":"n1","replayed":false}`)}
	_ = store.SaveKey(ctx, "main", "key-1", claim.ID, answer, now.Add(24*time.Hour))
	later, _ := store.ClaimKey(ctx, "main", "key-1", now.Add(time.Hour), now.Add(time.Hour+2*time.Minute))
	fmt.Println(later.State == bridge.KeyAnswered, later.Answer.Status)
	// Output:
	// true
	// true
	// true 201
}

// ownOrder is the order of the movable blocks that this bridge keeps when Muster sends no order, as a bridge that
// ignores order does. It is deliberately this example's own order, the text first, and not the protocol's default
// fields, text, labels, alerts, so that the example shows the two apart.
var ownOrder = []bridge.LayoutBlock{bridge.LayoutBlockLayoutBlockText, bridge.LayoutBlockLayoutBlockFields,
	bridge.LayoutBlockLayoutBlockLabels, bridge.LayoutBlockLayoutBlockAlerts}

// renderLayout writes a message as lines of a messenger from layout, the structured content of a Root message or a
// test message, and from body when Muster sent no layout. Its values are plain text; a messenger that reads markup
// would escape them here. The movable blocks follow the layout's order, or the bridge's own order without one.
func renderLayout(in bridge.MessageInput) string {
	l := in.Layout
	if l == nil {
		return in.Body
	}
	if l.Blocks != nil {
		return in.Emoji + " " + in.Title + "\n" + bridge.RenderBlocks(in.Body, *l.Blocks, nil)
	}
	mentions := map[string]bridge.Mention{}
	for _, m := range in.Mentions {
		mentions[m.Ref] = m
	}
	person := func(p bridge.LayoutPerson) string {
		if p.Ref != nil {
			if m, ok := mentions[*p.Ref]; ok {
				return "@" + m.ExternalId
			}
		}
		return p.Name
	}
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	add("%s %s", l.Status.Word, l.Title)
	// The notices come first: the mark of a test message is the first notice, and a reader must see it before the content.
	lines = append(lines, l.Notices...)
	add("Number: %d", l.Number)
	order := ownOrder
	if l.Order != nil {
		order = *l.Order
	}
	for _, block := range order {
		lines = append(lines, renderBlock(l, block)...)
	}
	if l.Owner != nil {
		add("Acknowledged by %s", person(*l.Owner))
	}
	for _, p := range l.Assignees {
		add("Paged: %s", person(p))
	}
	for _, link := range l.Links {
		add("%s: %s", link.Label, link.Url)
	}
	return strings.Join(lines, "\n")
}

// renderBlock writes the lines of one movable block of a layout. A block that the Route hides keeps its place in
// order and is empty, so it writes none.
func renderBlock(l *bridge.Layout, block bridge.LayoutBlock) []string {
	var lines []string
	switch block {
	case bridge.LayoutBlockLayoutBlockText:
		for _, s := range []string{l.Summary, l.Description} {
			if s != "" {
				lines = append(lines, s)
			}
		}
	case bridge.LayoutBlockLayoutBlockFields:
		for _, f := range l.Fields {
			lines = append(lines, f.Name+": "+f.Value)
		}
	case bridge.LayoutBlockLayoutBlockLabels:
		for _, label := range l.Labels {
			lines = append(lines, label.Key+"="+label.Value)
		}
	case bridge.LayoutBlockLayoutBlockAlerts:
		if a := l.Alerts; a != nil {
			values := make([]string, len(a.Values))
			for i, v := range a.Values {
				values[i] = v.Value
			}
			line := a.Label + ": " + strings.Join(values, ", ")
			if more := a.Total - len(a.Values); more > 0 {
				line += fmt.Sprintf(" and %d more", more)
			}
			lines = append(lines, line)
		}
	}
	return lines
}

// A bridge renders either body or layout. Muster sends layout for a Root message and a test message, and a bridge that
// renders it natively shows the number as a field of its own, the labels as key and value, the Alerts with the count
// of the ones it does not list, and the Owner as a Mention by the ref of the envelope's mentions. It lays the movable
// blocks out in the layout's order, in which a block the Route hides keeps its place while it is empty, and keeps its
// own order when Muster sends none.
func Example_layout() {
	n := &notebook{}
	b := newNotebookBridge(n)
	defer func() { _ = b.Close(context.Background()) }()

	// The Route shows the Alert list first and hides the text, a block in the middle, and the key labels: each keeps
	// its place in order, is empty, and writes no line.
	order := `"order":["alerts","text","fields","labels"],`
	text := `"summary":"Smoke test","description":"5xx above 5%",`
	body := `{"channel_id":"alerts","kind":"root","status":"acknowledged","color":"#f57c00","emoji":"x",` +
		`"title":"#42 HighErrorRate","link":{"url":"https://muster.example.org/alert-groups/42","label":"Open in Muster"},` +
		`"body":"**#42 HighErrorRate**","buttons":[],"notify":true,` +
		`"mentions":[{"ref":"a1","external_id":"U1","display_name":"Alice"}],` +
		`"layout":{"number":42,"title":"HighErrorRate","status":{"key":"acknowledged","word":"Acknowledged"},` + order +
		`"summary":"","description":"","fields":[{"name":"Severity","value":"critical"}],` +
		`"labels":[],` +
		`"alerts":{"label":"pod","total":9,"values":[{"value":"api-1","resolved":false},{"value":"api-2","resolved":false}]},` +
		`"assignees":[],"owner":{"name":"Alice Smith","ref":"a1"},"notices":["Reopened ×2"],` +
		`"links":[{"label":"Open in Muster","url":"https://muster.example.org/alert-groups/42"}]}}`
	post := func(key, body string) {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/messages",
			strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer example-token")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		b.Handler().ServeHTTP(w, r)
		fmt.Println(w.Code)
	}
	post("k1", body)
	fmt.Println(renderLayout(n.messages[0]))

	// A layout without order, from an earlier version of Muster, which showed every block: the bridge keeps its own
	// order. Without a layout it renders body.
	earlier := strings.Replace(body, order, "", 1)
	earlier = strings.Replace(earlier, `"summary":"","description":"",`, text, 1)
	earlier = strings.Replace(earlier, `"labels":[]`, `"labels":[{"key":"service","value":"api"}]`, 1)
	post("k2", earlier)
	fmt.Println(renderLayout(n.messages[1]))
	n.messages[1].Layout = nil
	fmt.Println(renderLayout(n.messages[1]))

	// A test message has the mark of a test as its first notice.
	test := strings.Replace(body, `"kind":"root"`, `"kind":"test"`, 1)
	test = strings.Replace(test, `"notices":["Reopened ×2"]`, `"notices":["🧪 Test message","Reopened ×2"]`, 1)
	post("k3", test)
	fmt.Println(renderLayout(n.messages[2]))
	// Output:
	// 201
	// Acknowledged HighErrorRate
	// Reopened ×2
	// Number: 42
	// pod: api-1, api-2 and 7 more
	// Severity: critical
	// Acknowledged by @U1
	// Open in Muster: https://muster.example.org/alert-groups/42
	// 201
	// Acknowledged HighErrorRate
	// Reopened ×2
	// Number: 42
	// Smoke test
	// 5xx above 5%
	// Severity: critical
	// service=api
	// pod: api-1, api-2 and 7 more
	// Acknowledged by @U1
	// Open in Muster: https://muster.example.org/alert-groups/42
	// **#42 HighErrorRate**
	// 201
	// Acknowledged HighErrorRate
	// 🧪 Test message
	// Reopened ×2
	// Number: 42
	// pod: api-1, api-2 and 7 more
	// Severity: critical
	// Acknowledged by @U1
	// Open in Muster: https://muster.example.org/alert-groups/42
}

// A plain text messenger knows how to render a service announcement. It keeps a new
// block kind in place through its CommonMark fallback. A missing fallback anywhere
// causes the complete body to be shown once.
func ExampleRenderBlocks() {
	blocks := []bridge.StructuredBlock{
		{Id: "a", Kind: "service", Format: "plain", Text: new("Started"), Fallback: "Started"},
		{Id: "b", Kind: "future", Format: "new", Fallback: "**Important**"},
		{Id: "c", Kind: "service", Format: "plain", Text: new("Finished"), Fallback: "Finished"},
	}
	render := func(block bridge.StructuredBlock) (string, bool) {
		if block.Kind == "service" && block.Format == "plain" && block.Text != nil {
			return "• " + *block.Text, true
		}
		return "", false
	}
	const body = "Started\n\n**Important**\n\nFinished"
	fmt.Println(bridge.RenderBlocks(body, blocks, render))
	blocks[2].Fallback = ""
	fmt.Println(bridge.RenderBlocks(body, blocks, render))
	// Output:
	// • Started
	//
	// **Important**
	//
	// • Finished
	// Started
	//
	// **Important**
	//
	// Finished
}

// inbox is a messenger's direct chat with one person, whose user id doubles as the chat id.
type inbox struct {
	person   string
	messages []bridge.DirectMessageInput
}

func (i *inbox) SendDirectMessage(_ context.Context, _ string, in bridge.DirectMessageInput) (bridge.DirectMessageSent, error) {
	if in.UserExternalId != i.person && in.Layout != nil {
		return bridge.DirectMessageSent{}, bridge.ForbiddenError("Unknown person.", bridge.ReasonAccountUnavailable)
	}
	if in.UserExternalId != i.person {
		return bridge.DirectMessageSent{}, bridge.ForbiddenError("Unknown person.")
	}
	i.messages = append(i.messages, in)
	return bridge.DirectMessageSent{ChatId: new(i.person), MessageId: strconv.Itoa(len(i.messages))}, nil
}

func (i *inbox) EditDirectMessage(_ context.Context, _, id string, in bridge.EditDirectMessageInput) error {
	number, err := strconv.Atoi(id)
	if err != nil || number < 1 || number > len(i.messages) || in.ChatId != i.person {
		return bridge.GoneError("No such Page.")
	}
	m := &i.messages[number-1]
	m.Body, m.Layout, m.Buttons = in.Body, &in.Layout, nil
	return nil
}

// The messenger shows plain text. The edit has one more notice before the title, the change of status.
func renderPage(m bridge.DirectMessageInput) string {
	l := m.Layout
	if l == nil {
		return m.Body
	}
	before := 2
	if l.Status.Key != bridge.LayoutStatusKeyFiring {
		before++
	}
	if len(l.Notices) < before || len(l.Links) != 1 {
		return m.Body
	}
	lines := append([]string{}, l.Notices[:before]...)
	lines = append(lines, l.Title, l.Links[0].Label+" "+l.Links[0].Url)
	lines = append(lines, l.Notices[before:]...)
	if m.Buttons != nil {
		for _, button := range *m.Buttons {
			lines = append(lines, "["+button.Label+"]")
		}
	}
	return strings.Join(lines, "\n")
}

// With direct_messages.pages the bridge receives a layout and, if offered, buttons. It keeps each button's
// Data for a press. The edit replaces the Page in the same chat and removes its buttons.
func Example_directMessagePage() {
	ctx := context.Background()
	chat := &inbox{person: "alice"}
	const heading = "Page · critical"
	const step = "Step 1 of the chain SRE · important"
	const route = "Route API · Team SRE"
	const link = "https://muster.example.org/alert-groups/42"
	const tail = step + "\nHighErrorRate\n[#42](" + link + ")\n" + route
	layout := bridge.Layout{
		Number: 42, Title: "HighErrorRate", Status: bridge.LayoutStatus{Key: bridge.LayoutStatusKeyFiring, Word: "Firing"},
		Notices: []string{heading, step, route}, Links: []bridge.LayoutLink{{Label: "#42", Url: link}},
		Order:  &[]bridge.LayoutBlock{"fields", "text", "labels", "alerts"},
		Fields: []bridge.LayoutField{}, Labels: []bridge.LayoutLabel{}, Assignees: []bridge.LayoutPerson{},
	}
	sent, err := chat.SendDirectMessage(ctx, "main", bridge.DirectMessageInput{
		UserExternalId: "alice", Body: heading + "\n" + tail, Layout: &layout,
		Buttons: &[]bridge.Button{
			{Label: "Acknowledge", Style: bridge.ButtonStylePrimary, Data: "ack.1.signed"},
			{Label: "Snooze 1h", Style: bridge.ButtonStyleNeutral, Data: "snooze.1.signed"},
		},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(renderPage(chat.messages[0]))

	const change = "Acknowledged by Alice at 03:21"
	edited := layout
	edited.Status = bridge.LayoutStatus{Key: bridge.LayoutStatusKeyAcknowledged, Word: "Acknowledged"}
	edited.Notices = []string{heading, change, step, route}
	err = chat.EditDirectMessage(ctx, "main", sent.MessageId, bridge.EditDirectMessageInput{
		ChatId: *sent.ChatId, Body: heading + "\n" + change + "\n" + tail, Layout: edited,
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(renderPage(chat.messages[0]))
	// Output:
	// Page · critical
	// Step 1 of the chain SRE · important
	// HighErrorRate
	// #42 https://muster.example.org/alert-groups/42
	// Route API · Team SRE
	// [Acknowledge]
	// [Snooze 1h]
	// Page · critical
	// Acknowledged by Alice at 03:21
	// Step 1 of the chain SRE · important
	// HighErrorRate
	// #42 https://muster.example.org/alert-groups/42
	// Route API · Team SRE
}

// pager is a gateway that keeps the notifications it was asked to send: a whole Gateway in a few lines.
type pager struct {
	mu   sync.Mutex
	sent []bridge.NotificationInput
	said string
}

func (p *pager) SendNotification(_ context.Context, _ string, in bridge.NotificationInput) (bridge.NotificationSent,
	error,
) {
	if !strings.HasPrefix(in.Contact, "+") {
		return bridge.NotificationSent{}, bridge.InvalidError("The contact is not a phone number.")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, in)
	return bridge.NotificationSent{NotificationId: "call-" + strconv.Itoa(len(p.sent))}, nil
}

func (p *pager) Answer(_ context.Context, _ string, ev bridge.ReportedEvent, _ string) (bridge.AnswerShownShownAs,
	error,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.said = "said to the person who acknowledged " + ev.NotificationID + " with " + ev.Data
	return bridge.AnswerShownShownAsNotification, nil
}

// A bridge whose only role is gateway has a Gateway and no Messenger. When the person acknowledges the call, the
// bridge reports it with Acknowledge, and Muster answers the event with Gateway.Answer.
func Example_gateway() {
	gw := &pager{}
	b, err := bridge.New(bridge.Config{
		Name:          "pager-bridge",
		Version:       "1.0.0",
		MessengerName: "Pager",
		Roles:         []bridge.Role{bridge.RoleGateway},
		Gateway:       gw,
		Bots:          []bridge.Bot{{Name: "main", Token: "example-token"}},
		Limits:        bridge.Limits{MaxBodyLength: 1000},
		Logger:        slog.New(slog.DiscardHandler),
	}, nil)
	if err != nil {
		panic(err)
	}
	defer func() { _ = b.Close(context.Background()) }()

	// What Muster sends to call a person.
	body := `{"contact":"+10000000001","text":"Alert 12 is firing","language":"en",` +
		`"action":{"data":"ack-1","label":"Press 1 to acknowledge"}}`
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/notifications",
		strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer example-token")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "k1")
	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)
	var sent bridge.NotificationSent
	if err := json.Unmarshal(w.Body.Bytes(), &sent); err != nil {
		panic(err)
	}
	fmt.Println(w.Code, sent.NotificationId)

	// The person presses 1 on the call.
	if err := b.Acknowledge(context.Background(), "main", sent.NotificationId); err != nil {
		panic(err)
	}
	fmt.Println(pollTypes(b))

	// Muster answers the event, so that the person hears it on the line.
	res := get(b.Handler(), "/v1/events?wait=0", "example-token")
	defer res.Body.Close()
	var batch struct {
		Events []struct {
			ID string `json:"id"`
		} `json:"events"`
	}
	if err := json.NewDecoder(res.Body).Decode(&batch); err != nil {
		panic(err)
	}
	answer := fmt.Sprintf(`{"event_id":%q,"text":"Acknowledged."}`, batch.Events[0].ID)
	r = httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/answers", strings.NewReader(answer))
	r.Header.Set("Authorization", "Bearer example-token")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "k2")
	w = httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)
	fmt.Println(w.Code, w.Body.String())
	fmt.Println(gw.said)
	// Output:
	// 201 call-1
	// [notification_acknowledged]
	// 200 {"replayed":false,"shown_as":"notification"}
	// said to the person who acknowledged call-1 with ack-1
}
