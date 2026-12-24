package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"rumbo-claude/protocol"
)

// answered returns the events of an answer with the blocks given, each as it
// starts and with what is added to it.
func answered(reason string, blocks ...[]string) []string {
	events := []string{`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"model","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":1,"cache_read_input_tokens":300,"cache_creation_input_tokens":20}}}`}

	for index, block := range blocks {
		events = append(events, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, index, block[0]))

		for _, delta := range block[1:] {
			events = append(events, fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, index, delta))
		}

		events = append(events, fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
	}

	return append(events, fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":25}}`, reason), messageStop)
}

func text(written string) []string {
	return []string{`{"type":"text","text":""}`, fmt.Sprintf(`{"type":"text_delta","text":%q}`, written)}
}

// served is the call of a tool the API runs, with its arguments in pieces.
func served(id, name string, input ...string) []string {
	out := []string{fmt.Sprintf(`{"type":"server_tool_use","id":%q,"name":%q,"input":{}}`, id, name)}

	for _, piece := range input {
		out = append(out, fmt.Sprintf(`{"type":"input_json_delta","partial_json":%q}`, piece))
	}

	return out
}

// found is what a search found.
func found(id string) string {
	return fmt.Sprintf(`{"type":"web_search_tool_result","tool_use_id":%q,"content":[{"type":"web_search_result","url":"https://www.go.dev/dl/","title":"Go","encrypted_content":"enc","page_age":null}]}`, id)
}

// sentBack is the content of the answer that went back in the last request.
func sentBack(server *api) any {
	return server.last().body["messages"].([]any)[1].(map[string]any)["content"]
}

// content is that of an answer, as the host keeps it.
func content(message protocol.Message) any {
	var out any
	raw, _ := json.Marshal(message.Content)
	json.Unmarshal(raw, &out)

	return out
}

func TestWhatTheModelThinksAndSearchesIsToldAndGoesBack(t *testing.T) {
	const citation = `{"type":"web_search_result_location","url":"https://www.go.dev/dl/","title":"Go","encrypted_index":"idx","cited_text":"go1.27.5 <b>"}`

	server := serve(t, func(map[string]any) ([]string, string) {
		return answered("end_turn",
			[]string{`{"type":"thinking","thinking":"","signature":"sig"}`, `{"type":"thinking_delta","thinking":"I should "}`, `{"type":"thinking_delta","thinking":"look."}`},
			served("srv_1", "web_search", `{"query": "go `, `release"}`),
			[]string{found("srv_1")},
			text("The latest is "),
			[]string{`{"type":"text","text":"","citations":[]}`, `{"type":"text_delta","text":"Go 1.27.5"}`, `{"type":"citations_delta","citation":` + citation + `}`, `{"type":"citations_delta","citation":` + citation + `}`},
			text("."),
		), ""
	})

	h := started(t, server, `{"web_search":true}`)
	params := protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("which go?")}}

	var said, thought strings.Builder

	answer, err := h.Complete(context.Background(), params, func(text string) { said.WriteString(text) }, func(text string) { thought.WriteString(text) })

	if err != nil {
		t.Fatal(err)
	}

	const read = "The latest is Go 1.27.5 ([go.dev](https://www.go.dev/dl/))."

	if said.String() != read {
		t.Errorf("said %q", said.String())
	}

	if thought.String() != "I should look.\nweb search: go release\n" {
		t.Errorf("thought %q", thought.String())
	}

	const thinking = `{"type":"thinking","thinking":"I should look.","signature":"sig"}`
	const call = `{"type":"server_tool_use","id":"srv_1","name":"web_search","input":{"query":"go release"}}`
	const texts = `{"type":"text","text":"The latest is "},{"type":"text","text":"Go 1.27.5","citations":[` + citation + `,` + citation + `]},{"type":"text","text":"."}`

	same(t, "kept", content(answer.Message), `[{"type":"opaque","data":`+thinking+`},{"type":"opaque","data":`+call+`},{"type":"opaque","data":`+found("srv_1")+`},
		{"type":"opaque","data":{"type":"anthropic.cited","blocks":[`+texts+`]}},{"type":"text","text":"`+read+`"}]`)

	// It all goes back as it came, also when it cannot search any more.
	params.Messages = append(params.Messages, answer.Message, person("thanks"))
	params.Options = json.RawMessage(`{"web_search":false}`)

	if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
		t.Fatal(err)
	}

	same(t, "sent back", sentBack(server), `[`+thinking+`,`+call+`,`+found("srv_1")+`,`+texts+`]`)
}

// The usage of an answer is the sum of what the model read each time, and
// the conversation takes what it read the last.
func TestWhatAConversationTakesIsWhatTheModelReadLast(t *testing.T) {
	search, page := served("srv_1", "web_search", `{"query":"go"}`), []string{found("srv_1")}

	// It read 332 tokens the first time.
	for _, tc := range []struct {
		name   string
		read   int64
		blocks [][]string
		want   int64
	}{
		{"no tools", 332, [][]string{text("Hi.")}, 0},
		{"twice, the rest the second time", 332 + 5000, [][]string{search, page, text("Found.")}, 5000 + 25},
		{"twice, for two searches at once", 332 + 5000, [][]string{search, search, page, page, text("Found.")}, 5000 + 25},
		{"three times, growing evenly", 332 + 1332 + 2332, [][]string{search, page, search, page, text("Found.")}, 2332 + 25},
		{"once, with what a call of before found", 332, [][]string{page, text("Found.")}, 332 + 25},
		{"once, before a call the API did not run", 332, [][]string{search, {`{"type":"tool_use","id":"t","name":"look","input":{}}`}}, 332 + 25},
	} {
		server := serve(t, func(map[string]any) ([]string, string) {
			events := answered("end_turn", tc.blocks...)
			events[len(events)-2] = fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":%d,"output_tokens":25,"cache_read_input_tokens":300,"cache_creation_input_tokens":20}}`, tc.read-320)

			return events, ""
		})

		answer, err := started(t, server, `{}`).Complete(context.Background(), protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("hi")}}, quiet, quiet)

		if err != nil || answer.Usage.Context != tc.want {
			t.Errorf("%s: context = %d, want %d, err = %v", tc.name, answer.Usage.Context, tc.want, err)
		}
	}
}

// The API runs a call that has no result when it goes on with the answer,
// and refuses one it does not go on with.
func TestACallTheAPIDidNotRunGoesBackOnlyToBeRun(t *testing.T) {
	server := serve(t, func(map[string]any) ([]string, string) {
		return answered("tool_use", served("srv_1", "web_fetch", `{"url":"https://go.dev/dl/"}`), []string{`{"type":"tool_use","id":"toolu_1","name":"look","input":{}}`}), ""
	})

	h := started(t, server, `{"web_fetch":true}`)
	params := protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("hi")}}

	answer, err := h.Complete(context.Background(), params, quiet, quiet)

	if err != nil {
		t.Fatal(err)
	}

	result := protocol.Block{Type: protocol.BlockToolResult, ID: "toolu_1", Text: "ok"}
	words := protocol.Block{Type: protocol.BlockText, Text: "wait"}

	const call = `{"type":"tool_use","id":"toolu_1","name":"look","input":{}}`
	const fetch = `{"type":"server_tool_use","id":"srv_1","name":"web_fetch","input":{"url":"https://go.dev/dl/"}}`

	for _, tc := range []struct {
		name, options string
		content       []protocol.Block
		want          string
	}{
		{"the results alone", `{}`, []protocol.Block{result}, `[` + fetch + `,` + call + `]`},
		{"without the tool", `{"web_fetch":false}`, []protocol.Block{result}, `[` + call + `]`},
		{"with words", `{}`, []protocol.Block{result, words}, `[` + call + `]`},
	} {
		params.Options = json.RawMessage(tc.options)
		params.Messages = []protocol.Message{person("hi"), answer.Message, {Role: protocol.RoleUser, Content: tc.content}}

		if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
			t.Fatal(err)
		}

		same(t, tc.name, sentBack(server), tc.want)
	}
}

func TestAnAnswerThatIsPausedGoesOn(t *testing.T) {
	server := serve(t, func(body map[string]any) ([]string, string) {
		if len(body["messages"].([]any)) == 1 {
			return answered("pause_turn", served("srv_1", "web_search", `{"query":"one"}`), []string{found("srv_1")}), ""
		}

		return answered("end_turn", text("Done.")), ""
	})

	params := protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("hi")}}
	answer, err := started(t, server, `{"web_search":true}`).Complete(context.Background(), params, quiet, quiet)

	if err != nil || answer.Stop != protocol.StopEnd {
		t.Fatalf("stop = %s, err = %v", answer.Stop, err)
	}

	const call = `{"type":"server_tool_use","id":"srv_1","name":"web_search","input":{"query":"one"}}`

	same(t, "sent back", sentBack(server), `[`+call+`,`+found("srv_1")+`]`)
	same(t, "kept", content(answer.Message), `[{"type":"opaque","data":`+call+`},{"type":"opaque","data":`+found("srv_1")+`},{"type":"text","text":"Done."}]`)

	// Both requests are paid, and the last says what the conversation takes.
	if want := (protocol.Usage{Input: 24, Output: 50, CacheRead: 600, CacheWrite: 40, Context: 357}); answer.Usage != want {
		t.Errorf("usage = %+v", answer.Usage)
	}

	// One that never stops resting is cut.
	server = serve(t, func(map[string]any) ([]string, string) { return answered("pause_turn", text("a")), "" })
	answer, err = started(t, server, `{}`).Complete(context.Background(), params, quiet, quiet)

	if err != nil || answer.Stop != protocol.StopMaxTokens || len(server.asked) != mostPauses+1 {
		t.Fatalf("stop = %s after %d requests, err = %v", answer.Stop, len(server.asked), err)
	}
}

// The newest models check that what came before a thinking is what it was,
// which it is not once a session goes on with other tools.
func TestAThinkingTheAPIDoesNotTakeBackIsLeftOut(t *testing.T) {
	const binding = `{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`

	server := serve(t, func(body map[string]any) ([]string, string) {
		raw, _ := json.Marshal(body["messages"])

		if thinking, _ := body["thinking"].(map[string]any); strings.Contains(string(raw), `"thinking"`) && thinking["block_binding"] == nil {
			return nil, "messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."
		}

		return answered("end_turn", text("ok")), ""
	})

	before := protocol.Message{Role: protocol.RoleAssistant, Content: []protocol.Block{
		opaque(reasoning{Type: "thinking", Signature: "sig"}), {Type: protocol.BlockText, Text: "Hello."},
	}}

	for _, tc := range []struct{ config, thinking, beta string }{
		{`{}`, binding, "," + bindingBeta},
		{`{"thinking":"disabled"}`, `{"type":"disabled"}`, ""},
	} {
		h := started(t, server, tc.config)
		server.asked = nil

		params := protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("hi"), before, person("go on")}}

		for range 2 {
			if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
				t.Fatal(err)
			}
		}

		same(t, tc.config, server.last().body["thinking"], tc.thinking)

		if betas := server.last().betas; betas != identity+tc.beta {
			t.Errorf("%s: betas = %s", tc.config, betas)
		}

		// It is refused once, and not asked again.
		if len(server.asked) != 3 {
			t.Errorf("%s: asked %d times", tc.config, len(server.asked))
		}
	}
}

// The model that takes over goes on from the text alone, and the API takes
// back nothing else of what the one that declined wrote, but for the tools
// it ran.
func TestAnAnswerAnotherModelTookOverGoesBackAsTheAPITakesIt(t *testing.T) {
	const mark = `{"type":"fallback","from":{"model":"model"},"to":{"model":"other"},"trigger":{"type":"refusal","category":"cyber"}}`
	const thinking = `{"type":"thinking","thinking":"","signature":"sig-b"}`

	server := serve(t, func(map[string]any) ([]string, string) {
		return answered("end_turn",
			[]string{`{"type":"thinking","thinking":"","signature":"sig-a"}`},
			text("Let me "),
			[]string{`{"type":"tool_use","id":"toolu_a","name":"look","input":{}}`},
			served("srv_a", "web_search"),
			[]string{found("srv_a")},
			served("srv_cut", "web_search", `{"que`),
			[]string{mark},
			[]string{thinking},
			text("look."),
		), ""
	})

	h := started(t, server, `{}`)
	params := protocol.CompleteParams{Model: "model", Messages: []protocol.Message{person("hi")}}
	answer, err := h.Complete(context.Background(), params, quiet, quiet)

	if err != nil {
		t.Fatal(err)
	}

	params.Messages = append(params.Messages, answer.Message, person("go on"))

	if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
		t.Fatal(err)
	}

	same(t, "sent back", sentBack(server), `[{"type":"text","text":"Let me "},{"type":"server_tool_use","id":"srv_a","name":"web_search","input":{}},`+found("srv_a")+`,`+mark+`,`+thinking+`,{"type":"text","text":"look."}]`)

	// The mark needs the preview also when no model can take over now.
	if betas := server.last().betas; betas != identity+","+fallbackBeta {
		t.Errorf("betas = %s", betas)
	}
}
