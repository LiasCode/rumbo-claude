package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"rumbo-claude/protocol"
)

// asked is one request for an answer, as the API gets it.
type asked struct {
	body  map[string]any
	betas string
}

// api is a server that answers each request with the events the function
// returns for it, or refuses it with the message, and keeps what it was
// asked.
type api struct {
	*httptest.Server
	asked []asked
}

func serve(t *testing.T, answer func(body map[string]any) (events []string, refusal string)) *api {
	t.Helper()
	server := &api{}

	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-should-retry", "false")

		if strings.Contains(r.URL.Path, "/models/") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"model","type":"model","max_input_tokens":200000}`)

			return
		}

		raw, _ := io.ReadAll(r.Body)
		request := asked{betas: r.Header.Get("anthropic-beta")}
		json.Unmarshal(raw, &request.body)
		server.asked = append(server.asked, request)

		events, refusal := answer(request.body)

		if refusal != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": refusal}})

			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		writeEvents(w, events...)
	}))

	t.Cleanup(server.Close)

	return server
}

func (s *api) last() asked { return s.asked[len(s.asked)-1] }

// started is a provider of the server with a configuration.
func started(t *testing.T, server *api, config string) *Handler {
	t.Helper()
	h := testHandler(t)
	h.apiURL = server.URL

	if _, err := h.Initialize(context.Background(), protocol.InitializeParams{Config: json.RawMessage(config)}); err != nil {
		t.Fatal(err)
	}

	return h
}

// person is a message of the person.
func person(text string) protocol.Message {
	return protocol.Message{Role: protocol.RoleUser, Content: []protocol.Block{{Type: protocol.BlockText, Text: text}}}
}

func quiet(string) {}

// same compares what was sent with the JSON expected of it.
func same(t *testing.T, what string, got any, want string) {
	t.Helper()
	var expected any

	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("%s: %v", want, err)
	}

	if !reflect.DeepEqual(got, expected) {
		raw, _ := json.Marshal(got)
		t.Errorf("%s\n got %s\nwant %s", what, raw, want)
	}
}

func TestEachOptionGoesAsTheAPITakesIt(t *testing.T) {
	server := serve(t, func(map[string]any) ([]string, string) {
		return []string{messageStart, messageEnd, messageStop}, ""
	})

	h := started(t, server, `{}`)

	params := protocol.CompleteParams{
		Model: "model", Messages: []protocol.Message{person("hi")},
		Tools: []protocol.ToolDef{{Name: "look", Schema: json.RawMessage(`{"type":"object"}`)}},
	}

	if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
		t.Fatal(err)
	}

	plain := server.last()

	if plain.betas != identity {
		t.Fatalf("betas = %s", plain.betas)
	}

	look := `{"name":"look","description":"","input_schema":{"type":"object"},"eager_input_streaming":true}`

	for _, tc := range []struct{ options, fields, beta string }{
		{`{"thinking":"adaptive"}`, `{"thinking":{"type":"adaptive"}}`, ""},
		// A budget is only of the thinking that takes one.
		{`{"thinking":"disabled","thinking_budget":2000,"thinking_display":"titles"}`, `{"thinking":{"type":"disabled"}}`, ""},
		{`{"thinking":"between_tools"}`, `{"thinking":{"type":"between_tools"}}`, ""},
		{`{"thinking":"enabled","thinking_budget":2000}`, `{"thinking":{"type":"enabled","budget_tokens":2000}}`, ""},
		// What is shown is of a thinking, which is then said to be there.
		{`{"thinking_display":"summarized"}`, `{"thinking":{"type":"adaptive","display":"summarized"}}`, ""},
		{`{"thinking_display":"titles"}`, `{"thinking":{"type":"adaptive","display":"titles"}}`, titlesBeta},
		{`{"thinking":"adaptive","thinking_display":"updates"}`, `{"thinking":{"type":"adaptive","display":"updates"}}`, updatesBeta},
		{`{"speed":"fast"}`, `{"speed":"fast"}`, fastBeta},
		{`{"task_budget":50000,"effort":"low"}`, `{"output_config":{"effort":"low","task_budget":{"type":"tokens","total":50000}}}`, taskBudgetBeta},
		{`{"fallback":"default"}`, `{"fallbacks":"default"}`, fallbackBeta},
		{`{"fallback":"claude-a, claude-b","speed":"fast"}`, `{"fallbacks":[{"model":"claude-a"},{"model":"claude-b"}],"speed":"fast"}`, fallbackBeta + "," + fastBeta},
		{`{"cache_ttl":"1h"}`, `{"cache_control":{"type":"ephemeral","ttl":"1h"}}`, ""},
		{`{"parallel_tools":false}`, `{"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`, ""},
		{`{"web_search":true}`, `{"tools":[` + look + `,{"type":"web_search_20250305","name":"web_search"}]}`, ""},
		// A page is cut unless a person says otherwise.
		{`{"web_fetch":true}`, `{"tools":[` + look + `,{"type":"web_fetch_20250910","name":"web_fetch","max_content_tokens":25000}]}`, ""},
		{`{"web_fetch":true,"web_fetch_tokens":0}`, `{"tools":[` + look + `,{"type":"web_fetch_20250910","name":"web_fetch"}]}`, ""},
		{
			`{"web_search":true,"web_fetch":true,"web_max_uses":5,"web_fetch_tokens":9000,"web_domains":"go.dev, docs.rs","web_country":"ES"}`,
			`{"tools":[` + look + `,
				{"type":"web_search_20250305","name":"web_search","max_uses":5,"allowed_domains":["go.dev","docs.rs"],"user_location":{"type":"approximate","country":"ES"}},
				{"type":"web_fetch_20250910","name":"web_fetch","max_uses":5,"max_content_tokens":9000,"allowed_domains":["go.dev","docs.rs"]}]}`, "",
		},
	} {
		params.Options = json.RawMessage(tc.options)

		if _, err := h.Complete(context.Background(), params, quiet, quiet); err != nil {
			t.Fatalf("%s: %v", tc.options, err)
		}

		var fields map[string]any
		json.Unmarshal([]byte(tc.fields), &fields)

		expected := map[string]any{}

		for name, value := range plain.body {
			expected[name] = value
		}

		for name, value := range fields {
			expected[name] = value
		}

		want, _ := json.Marshal(expected)
		same(t, tc.options, any(server.last().body), string(want))

		if betas := strings.TrimPrefix(strings.TrimPrefix(server.last().betas, identity), ","); betas != tc.beta {
			t.Errorf("%s: betas = %q, want %q", tc.options, betas, tc.beta)
		}
	}

	params.Options = json.RawMessage(`{"thinking":"enabled"}`)

	if _, err := h.Complete(context.Background(), params, quiet, quiet); err == nil || !strings.Contains(err.Error(), "set thinking_budget") {
		t.Fatalf("a thinking without its budget: %v", err)
	}
}

// What is chosen for a request comes before what is configured, a false and
// a zero included, and an empty value chooses nothing.
func TestTheOptionsOfARequestComeBeforeTheConfiguredOnes(t *testing.T) {
	configured := Config{Effort: "low", ParallelTools: true, WebSearch: true, TaskBudget: 20000}

	chosen, err := configured.with(json.RawMessage(`{"effort":"","web_search":false,"task_budget":0,"cache_ttl":"1h","speed":null}`))

	if want := (Config{Effort: "low", ParallelTools: true, CacheTTL: "1h"}); err != nil || chosen != want {
		t.Fatalf("chosen = %+v, err = %v", chosen, err)
	}
}

func TestTheModelsSayWhatTheyTake(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"type":"model","id":"old","display_name":"Old","max_input_tokens":1000000,"max_tokens":128000,
			"lifecycle":"deprecated","retires_at":"2027-01-22T00:00:00Z","capabilities":{
				"effort":{"supported":true,"low":{"supported":true},"high":{"supported":true},"xhigh":null,"max":{"supported":false}},
				"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"enabled":{"supported":false}}}}}],"has_more":false}`)
	}))
	defer server.Close()

	h := testHandler(t)
	h.apiURL = server.URL
	h.Initialize(context.Background(), protocol.InitializeParams{})

	listed, err := h.models(context.Background())

	want := "context 1M; answer 128k; effort low, high; thinking adaptive; deprecated, retires on 2027-01-22"

	if err != nil || len(listed.Values) != 1 || listed.Values[0].Description != want {
		t.Fatalf("models = %+v, err = %v", listed, err)
	}
}
