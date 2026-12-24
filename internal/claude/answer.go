package claude

import (
	"encoding/json"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"rumbo-claude/protocol"
)

// say tells what is only known when a block of an answer ends: the sources
// of a text, the end of a thought, or what the model looks for on the web.
func say(block sdk.ContentBlockUnion, emit, think func(text string)) {
	switch block.Type {
	case "text":
		if from := sources(block.Citations); from != "" {
			emit(from)
		}

	case "thinking":
		if block.Thinking != "" && !strings.HasSuffix(block.Thinking, "\n") {
			think("\n")
		}

	case servedBlock:
		if call := told(block); call != "" {
			think(call)
		}
	}
}

// result is an answer as the host takes it, given how many tokens the model
// read for it the first time.
func result(message sdk.Message, first int64) protocol.CompleteResult {
	out := protocol.CompleteResult{
		Message: protocol.Message{Role: protocol.RoleAssistant},
		Stop:    stop(message.StopReason),
		Usage: protocol.Usage{
			Input:      message.Usage.InputTokens,
			Output:     message.Usage.OutputTokens,
			CacheRead:  message.Usage.CacheReadInputTokens,
			CacheWrite: message.Usage.CacheCreationInputTokens,
			Context:    taken(message, first),
		},
	}

	content := accepted(message.Content)

	for start := 0; start < len(content); {
		end := start + 1

		for content[start].Type == "text" && end < len(content) && content[end].Type == "text" {
			end++
		}

		out.Message.Content = append(out.Message.Content, kept(content[start:end])...)
		start = end
	}

	return out
}

// accepted returns the blocks of an answer the API takes back. Of what a
// model wrote before it declined, the one that took over went on from the
// text alone, and the API takes back only that and the tools it ran.
func accepted(content []sdk.ContentBlockUnion) []sdk.ContentBlockUnion {
	last := -1
	found := map[string]bool{}

	for index, block := range content {
		switch block.Type {
		case fallbackBlock:
			last = index
		case searchedBlock, fetchedBlock:
			found[block.ToolUseID] = true
		}
	}

	var out []sdk.ContentBlockUnion

	for index, block := range content {
		switch block.Type {
		case "text", fallbackBlock, searchedBlock, fetchedBlock:
			out = append(out, block)

		case servedBlock:
			if index > last || found[block.ID] {
				out = append(out, block)
			}

		default:
			if index > last {
				out = append(out, block)
			}
		}
	}

	return out
}

// kept returns the blocks of the protocol that hold a block of an answer, or
// the texts that follow one another. The API cuts a text where what it cites
// changes, so those that cite are one text for the person, with its sources,
// after what the API wants back.
func kept(content []sdk.ContentBlockUnion) []protocol.Block {
	var out []protocol.Block
	var whole strings.Builder

	given := cited{Type: citedData}
	cites := false

	for _, block := range content {
		switch block.Type {
		case "text":
			out = append(out, protocol.Block{Type: protocol.BlockText, Text: block.Text})

			if block.Text != "" {
				given.Blocks = append(given.Blocks, citedText(block))
				cites = cites || len(block.Citations) > 0
				whole.WriteString(block.Text + sources(block.Citations))
			}

		case "tool_use":
			args := block.Input

			// Eagerly streamed arguments are not validated by the API. Invalid
			// ones travel as a JSON string, so the host can reject them.
			if !json.Valid(args) {
				args, _ = json.Marshal(string(args))
			}

			out = append(out, protocol.Block{Type: protocol.BlockToolCall, ID: block.ID, Name: block.Name, Args: args})

		case "thinking":
			out = append(out, opaque(reasoning{Type: "thinking", Thinking: block.Thinking, Signature: block.Signature}))

		case "redacted_thinking":
			out = append(out, opaque(reasoning{Type: "redacted_thinking", Data: block.Data}))

		case servedBlock, searchedBlock, fetchedBlock, fallbackBlock:
			out = append(out, protocol.Block{Type: protocol.BlockOpaque, Data: json.RawMessage(block.RawJSON())})
		}
	}

	if cites {
		return []protocol.Block{opaque(given), {Type: protocol.BlockText, Text: whole.String()}}
	}

	return out
}

// citedText is a text as the API takes it back, with what it cites.
func citedText(block sdk.ContentBlockUnion) json.RawMessage {
	text := struct {
		Type      string            `json:"type"`
		Text      string            `json:"text"`
		Citations []json.RawMessage `json:"citations,omitempty"`
	}{Type: "text", Text: block.Text}

	for _, citation := range block.Citations {
		text.Citations = append(text.Citations, json.RawMessage(citation.RawJSON()))
	}

	raw, _ := json.Marshal(text)

	return raw
}

func opaque(data any) protocol.Block {
	raw, _ := json.Marshal(data)

	return protocol.Block{Type: protocol.BlockOpaque, Data: raw}
}

// opaqueType returns the type of the data of an opaque block, which is empty
// when it has none, as that of another provider may.
func opaqueType(block protocol.Block) string {
	var data struct {
		Type string `json:"type"`
	}

	if block.Type == protocol.BlockOpaque {
		_ = json.Unmarshal(block.Data, &data)
	}

	return data.Type
}

// read is how many tokens of the conversation the model read.
func read(usage sdk.Usage) int64 {
	return usage.InputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
}

// taken returns how many tokens the conversation takes after an answer in
// which the API ran tools, or zero after any other. The model reads the
// conversation again after each round of tools, with what they found, and
// the usage is the sum. The API says what it read the first time. What it
// read the last is the rest when there were two, and with more it is taken
// to have grown evenly.
func taken(message sdk.Message, first int64) int64 {
	times, ran, answered := int64(1), false, false

	for index, block := range message.Content {
		isResult := block.Type == searchedBlock || block.Type == fetchedBlock
		afterResult := index > 0 && (message.Content[index-1].Type == searchedBlock || message.Content[index-1].Type == fetchedBlock)

		// Results that start an answer are of calls the one before left, and
		// were there the first time.
		if !isResult && afterResult && answered {
			times++
		}

		ran = ran || isResult || block.Type == servedBlock
		answered = answered || !isResult
	}

	if !ran {
		return 0
	}

	last := max(first, 2*read(message.Usage)/times-first)

	if times == 1 {
		last = read(message.Usage)
	}

	return last + message.Usage.OutputTokens
}

// joined makes whole an answer that went on after a pause. What it cost is
// the sum, and what the conversation takes is what the last request says.
func joined(before, after protocol.CompleteResult) protocol.CompleteResult {
	first, then := before.Usage, after.Usage

	if then.Context == 0 {
		then.Context = then.Input + then.Output + then.CacheRead + then.CacheWrite
	}

	after.Message.Content = append(before.Message.Content, after.Message.Content...)
	after.Usage = protocol.Usage{
		Input:      first.Input + then.Input,
		Output:     first.Output + then.Output,
		CacheRead:  first.CacheRead + then.CacheRead,
		CacheWrite: first.CacheWrite + then.CacheWrite,
		Context:    then.Context,
	}

	return after
}

func stop(reason sdk.StopReason) string {
	switch reason {
	case sdk.StopReasonEndTurn, sdk.StopReasonStopSequence:
		return protocol.StopEnd
	case sdk.StopReasonToolUse:
		return protocol.StopToolCalls
	// The context that fills while the model answers cuts it as the limit on
	// its length does, and so does a pause nobody goes on from.
	case sdk.StopReasonMaxTokens, sdk.StopReasonModelContextWindowExceeded, sdk.StopReasonPauseTurn:
		return protocol.StopMaxTokens
	case sdk.StopReasonRefusal:
		return protocol.StopRefusal
	}

	return string(reason)
}
