// SPDX-License-Identifier: MIT
// Copyright The Muster Authors

package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	replyEditBody = `{"channel_id":"alerts","message_id":"m1","thread_ref":"t-m1","body":"b","buttons":[]}`
	replyEditPath = "/v1/thread-replies/r1"
	profileBlocks = `[{"id":"a","kind":"labels","format":"inline","fallback":"a: 1","items":[{"name":"a","values":[{"value":"1"}]}]},` +
		`{"id":"b","kind":"unfamiliar","format":"next","fallback":"**B**"},` +
		`{"id":"c","kind":"labels","format":"inline","fallback":"c: 3","items":[{"name":"c","values":[{"value":"3"}]}]}]`
	damagedBlocks = `[{"id":"a","kind":"text","format":"plain","fallback":"First"},` +
		`{"id":"b","kind":"alerts","format":"b","fallback":"Last","rows":[{"resolved":"false"}]}]`
)

type profileOperation struct {
	id, method, path, body string
	status                 int
}

func profileOperations() []profileOperation {
	return []profileOperation{
		{opPostMessage, http.MethodPost, "/v1/messages", postBody, http.StatusCreated},
		{opEditMessage, http.MethodPatch, "/v1/messages/m1", editBody, http.StatusOK},
		{opReplyInThread, http.MethodPost, "/v1/messages/m1/thread-replies", replyBody, http.StatusCreated},
		{opEditThreadReply, http.MethodPatch, replyEditPath, replyEditBody, http.StatusOK},
	}
}

func (op profileOperation) root() bool {
	return op.id == opPostMessage || op.id == opEditMessage
}

func (op profileOperation) layout(blocks string) string {
	if op.root() {
		return `{"show_number":false,"show_status_word":false,"blocks":` + blocks + `}`
	}
	return `{"blocks":` + blocks + `}`
}

func profileContent(t testing.TB, call fakeCall) (string, json.RawMessage) {
	t.Helper()
	var content struct {
		Body   string          `json:"body"`
		Layout json.RawMessage `json:"layout"`
	}
	if err := json.Unmarshal(mustMarshal(call.in), &content); err != nil {
		t.Fatal(err)
	}
	return content.Body, content.Layout
}

func enableProfiles(c *Config) {
	c.Capabilities.StructuredBlocks = new(true)
	c.Capabilities.EditThreadReplies = new(true)
}

func TestRenderBlocks(t *testing.T) {
	var blocks []StructuredBlock
	if err := json.Unmarshal([]byte(profileBlocks), &blocks); err != nil {
		t.Fatal(err)
	}
	var ids []string
	render := func(block StructuredBlock) (string, bool) {
		ids = append(ids, block.Id)
		if block.Kind != "labels" || block.Format != "inline" {
			return "", false
		}
		item := (*block.Items)[0]
		return item.Name + "=" + (*item.Values)[0].Value, true
	}
	if got := RenderBlocks("complete", blocks, render); got != "a=1\n\n**B**\n\nc=3" || !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Fatalf("rendered %q in order %v", got, ids)
	}
	if got := RenderBlocks("complete", blocks, nil); got != "a: 1\n\n**B**\n\nc: 3" {
		t.Fatalf("fallback = %q", got)
	}
	for _, bad := range []StructuredBlock{
		{Id: "a", Kind: "future", Format: "v1", Fallback: "duplicate"},
		{Id: "d", Kind: "future", Format: "v1", Fallback: "\u00a0"},
		{Id: "d", Kind: "alerts", Format: "b", Fallback: "fourth", Rows: &[]StructuredRow{{Resolved: true}}},
	} {
		ids = nil
		if got := RenderBlocks("complete", append(slices.Clone(blocks), bad), render); got != "complete" || len(ids) != 0 {
			t.Fatalf("damaged last block rendered %q and called renderer with %v", got, ids)
		}
	}
}

func TestStructuredLayoutWire(t *testing.T) {
	for _, op := range profileOperations() {
		t.Run(op.id, func(t *testing.T) {
			b, m, _, _ := newTestBridge(t, enableProfiles)
			blocks := `[{"id":"r","kind":"alerts","format":"b","fallback":"✅ value","rows":[` +
				`{"line":"*literal*","resolved":true,"resolved_emoji":"✅","links":[{"label":"log","url":"https://example.org"}]}]}]`
			layouts := []string{op.layout(profileBlocks), op.layout(blocks)}
			if op.root() {
				layouts = append(layouts, layoutJSON, strings.TrimSuffix(layoutJSON, "}")+`,`+op.layout(blocks)[1:])
			}
			for i, layout := range layouts {
				body := withLayout(op.body, layout)
				rec := do(t, b.Handler(), op.method, op.path, tokenMain, key("k"+strconv.Itoa(i)), body)
				if rec.Code != op.status {
					t.Fatalf("layout %d: %d %s", i, rec.Code, rec.Body)
				}
				got, wire := profileContent(t, m.recorded()[i])
				if got != "b" || !reflect.DeepEqual(decodeJSON(t, wire), decodeJSON(t, []byte(layout))) {
					t.Fatalf("decoded body %q, layout %s, want %s", got, wire, layout)
				}
			}
		})
	}
}

func TestProfileLayoutIsolation(t *testing.T) {
	for _, op := range profileOperations() {
		t.Run(op.id, func(t *testing.T) {
			b, m, _, logs := newTestBridge(t, enableProfiles)
			invalid := []string{
				`"wrong"`, `null`, `{}`, op.layout("[]"), op.layout(damagedBlocks),
				op.layout(strings.Replace(profileBlocks, `"id":"c"`, `"id":"a"`, 1)),
				op.layout(strings.Replace(profileBlocks, `"fallback":"**B**"`, `"fallback":" "`, 1)),
				op.layout(strings.Replace(profileBlocks, `"fallback":"**B**"`, `"future":"secret extension"`, 1)),
				op.layout(`[{"id":"b","kind":"alerts","format":"b","fallback":"ok","rows":[{"resolved":true}]}]`),
				op.layout(`[{"id":"b","kind":"alerts","format":"b","fallback":"ok","firing_count":9223372036854775808}]`),
			}
			if op.root() {
				invalid = append(invalid, strings.TrimSuffix(layoutJSON, "}")+`,`+op.layout(damagedBlocks)[1:],
					strings.Replace(layoutJSON, `"word":"Firing"`, `"word":""`, 1),
					strings.TrimSuffix(layoutJSON, "}")+`,"blocks":`+profileBlocks+`}`)
			}
			for i, layout := range invalid {
				rec := do(t, b.Handler(), op.method, op.path, tokenMain, key("k"+strconv.Itoa(i)), withLayout(op.body, layout))
				if rec.Code != op.status {
					t.Fatalf("case %d: %d %s", i, rec.Code, rec.Body)
				}
				if body, got := profileContent(t, m.recorded()[i]); got != nil || body != "b" {
					t.Fatalf("case %d: got body %q and layout %s", i, body, got)
				}
			}
			if strings.Contains(logs.String(), "secret extension") {
				t.Fatalf("layout value in log: %s", logs.String())
			}
			for _, body := range []string{
				strings.Replace(op.body, `"body":"b",`, "", 1),
				strings.Replace(op.body, `"buttons":[]`, `"buttons":null`, 1),
				withBody(op.body, strings.Repeat("界", 501)), withButtons(op.body, 4, "data"),
			} {
				rec := do(t, b.Handler(), op.method, op.path, tokenMain, key("bad"), withLayout(body, op.layout(damagedBlocks)))
				wantProblem(t, rec, http.StatusBadRequest, ClassInvalid)
			}
			if calls := m.recorded(); len(calls) != len(invalid) {
				t.Fatalf("a malformed envelope reached the messenger: %d calls", len(calls))
			}
		})
	}
}

type profileCase struct {
	Name        string
	RootOnly    bool `json:"root_only"`
	Legacy      bool
	Blocks      []any
	Body        string
	Buttons     any
	Layout      any
	Omit        string
	Expected    string
	Status      int
	FallbackIDs []string `json:"fallback_ids"`
	Display     []string
}

type profileFeatures struct {
	Case        string
	Structured  bool `json:"structured_blocks"`
	Editor      bool `json:"edit_thread_replies"`
	Root        bool `json:"root_layout"`
	Thread      bool `json:"thread_layout"`
	Patch       bool
	PatchLayout bool `json:"patch_layout"`
}

type profileBound struct {
	Size int
	Fits bool
}

type profileLimits struct {
	JSON  []profileBound `json:"json_bytes"`
	Title []profileBound `json:"title_code_points"`
	Body  []int          `json:"body_code_points"`
}

var expectedLimits = profileLimits{
	JSON:  []profileBound{{4194303, true}, {4194304, true}, {4194305, false}},
	Title: []profileBound{{511, true}, {512, true}, {513, false}},
	Body:  []int{500, 4000, 100000},
}

func TestProfileCorpus(t *testing.T) {
	if os.Getenv("MUSTER_TEST_CORPUS") == "" {
		t.Skip("make test-corpus fetches the matching protocol fixtures")
	}
	data, err := os.ReadFile("bin/profile-blocks.json")
	if err != nil {
		t.Fatal(err)
	}
	const digest = "597e8c05b0ea9ac98d78c0d81e98bfb522d09c3eacdf19e0e96756875ef8cc11"
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != digest {
		t.Fatalf("unexpected Bridge corpus SHA-256 %s, want %s", got, digest)
	}
	var corpus struct {
		Version           int
		Features, Refresh []profileFeatures
		Requests          map[string]map[string]any
		Success           map[string]int
		Legacy            map[string]any
		Cases             []profileCase
		Limits            profileLimits
	}
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatal(err)
	}
	if corpus.Version != 1 || len(corpus.Features) != 4 || len(corpus.Refresh) != 2 || !reflect.DeepEqual(corpus.Limits, expectedLimits) {
		t.Fatal("unexpected feature or boundary matrix")
	}
	for _, op := range profileOperations() {
		t.Run(op.id, func(t *testing.T) {
			if corpus.Success[op.id] != op.status {
				t.Fatalf("unexpected status %d", corpus.Success[op.id])
			}
			for _, row := range corpus.Cases {
				if row.RootOnly && !op.root() {
					continue
				}
				t.Run(row.Name, func(t *testing.T) {
					b, m, _, _ := newTestBridge(t, enableProfiles)
					request := maps.Clone(corpus.Requests[op.id])
					row.apply(op, request, corpus.Legacy)
					wire := mustMarshal(request)
					rec := do(t, b.Handler(), op.method, op.path, tokenMain, key("corpus"), string(wire))
					calls := m.recorded()
					if row.Expected == "reject" {
						wantProblem(t, rec, row.Status, ClassInvalid)
						if len(calls) != 0 || len(row.Display) != 0 {
							t.Fatal("rejected envelope reached the display")
						}
						return
					}
					if rec.Code != op.status || len(calls) != 1 {
						t.Fatalf("got %d %s and %d calls", rec.Code, rec.Body, len(calls))
					}
					got := op.received(t, calls[0])
					want := decodeJSON(t, wire)
					if row.Expected == "body" {
						delete(want, "layout")
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("handler received %v, want %v", got, want)
					}
					if row.Legacy {
						row.checkLegacy(t, got, corpus.Legacy)
					}
					row.checkDisplay(t, calls[0])
				})
			}
			op.checkLimits(t, corpus.Requests[op.id], corpus.Limits)
		})
	}
	for _, row := range corpus.Features {
		t.Run(fmt.Sprintf("blocks=%t/editor=%t", row.Structured, row.Editor), func(t *testing.T) {
			checkProfileFeatures(t, &fakeMessenger{}, row)
		})
	}
	for _, row := range corpus.Refresh {
		t.Run(row.Case, func(t *testing.T) {
			m := &fakeMessenger{}
			checkProfileFeatures(t, m, profileFeatures{Structured: true, Editor: true, Root: true, Thread: true, Patch: true, PatchLayout: true})
			// The updated replica serves the same messenger with one capability withdrawn.
			checkProfileFeatures(t, m, row)
		})
	}
}

func (op profileOperation) received(t *testing.T, call fakeCall) map[string]any {
	t.Helper()
	ids := map[string]string{opPostMessage: "", opEditMessage: "m1", opReplyInThread: "m1", opEditThreadReply: "r1"}
	if call.bot != "main" || call.id != ids[op.id] || !strings.EqualFold(call.method, op.id) {
		t.Fatalf("%s dispatched to %s with bot %q and ID %q", op.id, call.method, call.bot, call.id)
	}
	return decodeJSON(t, mustMarshal(call.in))
}

func (row profileCase) apply(op profileOperation, request, legacy map[string]any) {
	layout := map[string]any{}
	if row.Legacy {
		request["title"] = "#1 Disk full"
		layout = maps.Clone(legacy)
		if row.Name == "attached" {
			layout["summary"] = ""
			layout["notices"] = row.Display
		}
	}
	if row.Blocks != nil {
		layout["blocks"] = row.Blocks
		if op.root() {
			layout["show_number"], layout["show_status_word"] = row.Legacy, false
		}
	}
	if len(layout) != 0 {
		request["layout"] = layout
	}
	if row.Layout != nil {
		request["layout"] = row.Layout
	}
	if row.Body != "" {
		request["body"] = row.Body
	}
	if row.Buttons != nil {
		request["buttons"] = row.Buttons
	}
	delete(request, row.Omit)
}

func (row profileCase) checkLegacy(t *testing.T, got, legacy map[string]any) {
	t.Helper()
	layout, ok := got["layout"].(map[string]any)
	if !ok || got["title"] != "#1 Disk full" {
		t.Fatalf("missing Compact layout or numbered heading: %v", got)
	}
	if row.Name == "attached" {
		if layout["show_number"] != true || layout["show_status_word"] != false || layout["summary"] != "" ||
			!reflect.DeepEqual(layout["notices"], []any{"Attached to #7"}) {
			t.Fatalf("wrong Attached projection: %v", layout)
		}
	} else if !reflect.DeepEqual(layout, legacy) {
		t.Fatalf("Compact projection changed: %v", layout)
	}
}

func (row profileCase) checkDisplay(t *testing.T, call fakeCall) {
	t.Helper()
	body, layout := profileContent(t, call)
	var projection struct {
		Blocks  []StructuredBlock
		Summary string
	}
	if layout != nil {
		if err := json.Unmarshal(layout, &projection); err != nil {
			t.Fatal(err)
		}
	}
	var display, fallback []string
	switch row.Expected {
	case "legacy":
		display = []string{projection.Summary}
	case "body":
		display = []string{body}
	case "blocks":
		rendered := RenderBlocks(body, projection.Blocks, func(block StructuredBlock) (string, bool) {
			var value string
			switch {
			case block.Kind == "labels" && block.Format == "inline":
				item := (*block.Items)[0]
				value = item.Name + ": " + (*item.Values)[0].Value
			case block.Kind == "service" && block.Format == "plain":
				value = *block.Text
			case block.Kind == "alerts" && block.Format == "b":
				// The wire comparison above checks every plain row, pinned emoji and link.
				// Keep the supplied CommonMark for the original emphasis and escaping.
				value = block.Fallback
			default:
				display = append(display, block.Fallback)
				fallback = append(fallback, block.Id)
				return "", false
			}
			display = append(display, value)
			return value, true
		})
		if rendered != strings.Join(row.Display, "\n\n") {
			t.Fatalf("rendered %q, want %q", rendered, row.Display)
		}
	default:
		t.Fatalf("unrecognized expected result %q", row.Expected)
	}
	if !slices.Equal(display, row.Display) || !slices.Equal(fallback, row.FallbackIDs) {
		t.Fatalf("display %q and fallback IDs %q, want %q and %q", display, fallback, row.Display, row.FallbackIDs)
	}
}

func checkProfileFeatures(t *testing.T, m *fakeMessenger, row profileFeatures) {
	t.Helper()
	cfg := testConfig(newFakeClock(), io.Discard)
	cfg.Capabilities.StructuredBlocks = new(row.Structured)
	cfg.Capabilities.EditThreadReplies = new(row.Editor)
	cfg.Capabilities.Delete = nil
	b, err := New(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close(context.Background()) }()
	h := b.Handler()
	info := decodeJSON(t, do(t, h, http.MethodGet, "/v1/info", tokenMain, nil, "").Body.Bytes())
	caps := info["capabilities"].(map[string]any)
	if caps["structured_blocks"] != row.Structured || caps["edit_thread_replies"] != row.Editor || caps["delete"] != nil {
		t.Fatalf("wrong capabilities: %v", caps)
	}
	for _, op := range profileOperations() {
		if row.Case != "" && op.id != opEditThreadReply {
			continue
		}
		before := len(m.recorded())
		body := withLayout(op.body, op.layout(profileBlocks))
		rec := do(t, h, op.method, op.path, tokenMain, key(op.id), body)
		calls := m.recorded()
		if op.id == opEditThreadReply && !row.Patch {
			wantProblem(t, rec, http.StatusNotFound, ClassInvalid)
			if len(calls) != before {
				t.Fatal("edit dispatched after the capability was withdrawn")
			}
			continue
		}
		if rec.Code != op.status || len(calls) != before+1 {
			t.Fatalf("%s answered %d %s with %d calls", op.id, rec.Code, rec.Body, len(calls)-before)
		}
		want := row.Thread
		if op.root() {
			want = row.Root
		} else if op.id == opEditThreadReply {
			want = row.PatchLayout
		}
		text, layout := profileContent(t, calls[before])
		if text != "b" || (layout != nil) != want {
			t.Fatalf("%s received %q, layout %s, want layout present %t", op.id, text, layout, want)
		}
	}
}

func TestProfileLimits(t *testing.T) {
	for _, op := range profileOperations() {
		t.Run(op.id, func(t *testing.T) {
			op.checkLimits(t, decodeJSON(t, []byte(op.body)), expectedLimits)
		})
	}
}

func (op profileOperation) checkLimits(t *testing.T, request map[string]any, limits profileLimits) {
	t.Helper()
	for _, test := range limits.JSON {
		t.Run(fmt.Sprintf("json-%d", test.Size), func(t *testing.T) {
			raw := op.sizedJSON(t, request, test.Size)
			got := checkProfileLimit(t, op, raw, 500, test.Fits)
			if test.Fits {
				op.checkSizedPayload(t, got)
			}
		})
	}
	if op.root() {
		for _, test := range limits.Title {
			t.Run(fmt.Sprintf("title-%d", test.Size), func(t *testing.T) {
				envelope := maps.Clone(request)
				envelope["title"] = strings.Repeat("🔔", test.Size)
				envelope["emoji"] = "🔴"
				envelope["body"] = strings.Repeat("界", 500)
				checkProfileLimit(t, op, string(mustMarshal(envelope)), 500, test.Fits)
			})
		}
	}
	for _, limit := range limits.Body {
		for _, n := range []int{limit - 1, limit, limit + 1} {
			t.Run(fmt.Sprintf("body-%d/%d", limit, n), func(t *testing.T) {
				envelope := maps.Clone(request)
				envelope["body"] = "界🔔&<\n" + strings.Repeat("я", n-5)
				envelope["layout"] = decodeJSON(t, []byte(op.layout(profileBlocks)))
				checkProfileLimit(t, op, string(mustMarshal(envelope)), limit, n <= limit)
			})
		}
	}
}

// Fill a typed field after accounting for all JSON escaping and the complete envelope.
func (op profileOperation) sizedJSON(t *testing.T, request map[string]any, size int) string {
	t.Helper()
	fields := maps.Clone(request)
	if len(fields["buttons"].([]any)) == 0 {
		fields["buttons"] = []any{map[string]any{"label": "Ack", "style": "primary", "data": "a1.k1.c2ln"}}
	}
	if _, ok := fields["channel_id"]; ok {
		fields["channel_id"] = "ch-alerts/\"\\界"
	}
	if _, ok := fields["thread_ref"]; ok {
		fields["thread_ref"] = "t-m1/\"\\界"
	}
	if op.method == http.MethodPost {
		fields["notify"] = true
		fields["body"] = fields["body"].(string) + " [@Alice](muster-mention:a1)"
		fields["mentions"] = []any{map[string]any{"ref": "a1", "external_id": "alice", "display_name": "Alice"}}
	}
	const prefix = "界🔔\"\\<&>\n"
	block := map[string]any{"kind": "future", "format": "v2", "id": "x", "fallback": fields["body"], "text": prefix}
	layout := map[string]any{"blocks": []any{block}}
	if op.root() {
		layout["show_number"], layout["show_status_word"] = false, false
	}
	fields["layout"] = layout
	block["text"] = prefix + strings.Repeat("x", size-len(mustMarshal(fields)))
	wire := string(mustMarshal(fields))
	if len(wire) != size || strings.HasSuffix(wire, "\n") || !strings.Contains(wire, `界🔔\"\\\u003c\u0026\u003e\nx`) {
		t.Fatalf("expected %d escaped bytes, got %d", size, len(wire))
	}
	return wire
}

func (op profileOperation) checkSizedPayload(t *testing.T, got map[string]any) {
	t.Helper()
	if len(got["buttons"].([]any)) == 0 {
		t.Fatal("missing buttons")
	}
	if op.method == http.MethodPost {
		mentions := got["mentions"].([]any)
		if got["notify"] != true || len(mentions) != 1 || mentions[0].(map[string]any)["external_id"] != "alice" ||
			!strings.Contains(got["body"].(string), "[@Alice](muster-mention:a1)") {
			t.Fatal("expected a Loud create with a person Mention")
		}
	}
	if (op.id == opPostMessage || op.id == opEditThreadReply) && got["channel_id"] != "ch-alerts/\"\\界" {
		t.Fatal("incorrect channel address")
	}
	if !op.root() && got["thread_ref"] != "t-m1/\"\\界" {
		t.Fatal("incorrect Thread reference")
	}
	if op.id == opEditThreadReply && got["message_id"] != "m1" {
		t.Fatal("incorrect parent message")
	}
	blocks := got["layout"].(map[string]any)["blocks"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("got %d blocks, want one", len(blocks))
	}
	block := blocks[0].(map[string]any)
	if block["fallback"] != got["body"] || !strings.HasPrefix(block["text"].(string), "界🔔\"\\<&>\nx") {
		t.Fatal("expected a complete fallback and padded plain text")
	}
}

func checkProfileLimit(t *testing.T, op profileOperation, body string, limit int, fits bool) map[string]any {
	t.Helper()
	b, m, _, _ := newTestBridge(t, func(c *Config) {
		enableProfiles(c)
		c.Limits.MaxBodyLength = limit
	})
	rec := do(t, b.Handler(), op.method, op.path, tokenMain, key("limit"), body)
	if !fits {
		wantProblem(t, rec, http.StatusBadRequest, ClassInvalid)
		if len(m.recorded()) != 0 {
			t.Fatal("oversized request reached the Messenger")
		}
		return nil
	}
	if rec.Code != op.status || len(m.recorded()) != 1 {
		t.Fatalf("expected one delivery, got %d %s", rec.Code, rec.Body)
	}
	request := decodeJSON(t, []byte(body))
	got := op.received(t, m.recorded()[0])
	if !reflect.DeepEqual(got, request) {
		t.Fatal("the in-budget request lost a field, a block or some of its content")
	}
	return got
}
