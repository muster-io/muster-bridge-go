// SPDX-License-Identifier: MIT
// Copyright The Muster Authors

package bridge

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
)

// RenderBlocks renders validated blocks received by a [Messenger] in their original order.
// Return false from render for an unfamiliar kind or format to use just that block's CommonMark
// fallback. A nil render uses every fallback. Without a usable layout the result is body alone.
func RenderBlocks(body string, blocks []StructuredBlock, render func(StructuredBlock) (string, bool)) string {
	if !usableBlocks(blocks) {
		return body
	}
	parts := make([]string, len(blocks))
	for i, block := range blocks {
		parts[i] = block.Fallback
		if render != nil {
			if text, ok := render(block); ok {
				parts[i] = text
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// In addition to schema validation, check the rules that span fields or occurrences before rendering any.
func usableBlocks(blocks []StructuredBlock) bool {
	seen := make(map[string]bool, len(blocks))
	for _, block := range blocks {
		if block.Id == "" || seen[block.Id] || block.Kind == "" || block.Format == "" || strings.TrimSpace(block.Fallback) == "" {
			return false
		}
		seen[block.Id] = true
		if block.Rows != nil {
			for _, row := range *block.Rows {
				if row.Resolved && (row.ResolvedEmoji == nil || strings.TrimSpace(*row.ResolvedEmoji) == "") {
					return false
				}
			}
		}
	}
	return len(blocks) != 0
}

// MarshalJSON preserves the blocks-only form. The generated Layout also represents Compact,
// whose required fields would otherwise add a fictitious number and status to a hidden heading.
func (l Layout) MarshalJSON() ([]byte, error) {
	if l.Blocks != nil && l.Status.Key == "" && l.ShowNumber != nil && l.ShowStatusWord != nil {
		return json.Marshal(StructuredRootLayout{
			Blocks: *l.Blocks, ShowNumber: *l.ShowNumber, ShowStatusWord: *l.ShowStatusWord,
		})
	}
	type compact Layout
	return json.Marshal(compact(l))
}

func (c *call) rootLayout() *Layout {
	var layout Layout
	if !c.decodeLayout(&layout, false) {
		return nil
	}
	if layout.Status.Key != "" && strings.TrimSpace(layout.Status.Word) == "" {
		c.droppedLayout("/status/word")
		return nil
	}
	if layout.Blocks != nil && (layout.ShowNumber == nil || layout.ShowStatusWord == nil || !usableBlocks(*layout.Blocks)) {
		c.droppedLayout("")
		return nil
	}
	return &layout
}

func (c *call) threadLayout() *ThreadLayout {
	var layout ThreadLayout
	if !c.decodeLayout(&layout, true) {
		return nil
	}
	if !usableBlocks(layout.Blocks) {
		c.droppedLayout("")
		return nil
	}
	if c.op.id == opEditThreadReply {
		for _, block := range layout.Blocks {
			if mentionMarker.MatchString(block.Fallback) {
				c.droppedLayout("")
				return nil
			}
		}
	}
	return &layout
}

// Validate the whole optional projection before decoding its typed fields. Even a valid
// Compact prefix is unsafe if the accompanying structured projection was withdrawn or damaged.
func (c *call) decodeLayout(dst any, thread bool) bool {
	if c.layout == nil {
		return false
	}
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(c.layout))
	decoder.UseNumber()
	if decoder.Decode(&fields) != nil || fields == nil {
		c.droppedLayout("")
		return false
	}
	name := "CompactLayout"
	_, blocks := fields["blocks"]
	_, number := fields["show_number"]
	_, word := fields["show_status_word"]
	if thread || blocks || number || word {
		if enabled := c.b.info.Capabilities.StructuredBlocks; enabled == nil || !*enabled {
			return false
		}
		name = "ChannelLayout"
		if thread {
			name = "ThreadLayout"
		}
	}
	schema := c.b.proto.doc.Components.Schemas[name].Value
	if err := schema.VisitJSON(fields); err != nil {
		c.droppedLayout(schemaProblem(err))
		return false
	}
	keepExactFields(fields, schema)
	if json.Unmarshal(mustMarshal(fields), dst) != nil {
		c.droppedLayout("")
		return false
	}
	return true
}

func (c *call) droppedLayout(reason string) {
	c.log(slog.LevelWarn, "bridge: layout dropped, the message is sent without it",
		slog.String("reason", cutRunes(c.b.redact("/layout"+reason), maxDetail)))
}
