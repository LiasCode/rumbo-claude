// Package claude implements the external Claude subscription provider.
package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"rumbo-claude/internal/credentials"
	"rumbo-claude/protocol"
)

// Streaming removes the timeout concern, so the default leaves room to think
// and to write whole files.
const defaultMaxTokens = 64_000

// mostPauses is how many times an answer that is paused goes on.
const mostPauses = 10

// changed is what the API says when something came before a thinking that is
// not what the model thought about. Nothing but its words tells this
// failure.
const changed = "bound to a different conversation"

// identity is what the requests of a Claude Code sign-in name in the
// anthropic-beta header, before what each one uses.
const identity = "claude-code-20250219,oauth-2025-04-20"

// Handler serves one host connection. Multiple processes share the token store.
type Handler struct {
	client  sdk.Client
	config  Config
	windows map[string]int64
	// forgetting are the models that did not take the thinking of a
	// conversation back, which are asked to do without it from then on.
	forgetting map[string]bool
	mu         sync.Mutex
	keys       credentials.Store
	http       *http.Client
	tokenURL   string
	apiURL     string
}

func New() *Handler {
	return &Handler{
		config:  defaults,
		windows: map[string]int64{}, forgetting: map[string]bool{}, keys: credentials.Default("claude"),
		http:     &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		tokenURL: "https://platform.claude.com/v1/oauth/token",
		apiURL:   "https://api.anthropic.com",
	}
}

// Initialize implements protocol.Handler.
func (h *Handler) Initialize(_ context.Context, params protocol.InitializeParams) (protocol.InitializeResult, error) {
	if len(params.Config) > 0 {
		if err := json.Unmarshal(params.Config, &h.config); err != nil {
			return protocol.InitializeResult{}, fmt.Errorf("invalid config: %w", err)
		}
	}

	if h.config.Effort != "" && !slices.Contains(efforts, h.config.Effort) {
		return protocol.InitializeResult{}, fmt.Errorf("invalid config: effort is one of %s, or empty, not %q", strings.Join(efforts, ", "), h.config.Effort)
	}

	h.client = sdk.NewClient(
		option.WithBaseURL(h.apiURL), option.WithHTTPClient(h.http),
		option.WithAuthToken(""),
		option.WithHeader("User-Agent", "claude-cli/2.1.322"),
		option.WithHeader("x-app", "cli"),
		option.WithHeader("anthropic-beta", identity),
	)

	// Report the effective configuration for the host's settings view.
	config, _ := json.Marshal(h.config)

	return protocol.InitializeResult{Protocol: protocol.Version, Name: "claude", Config: config, Description: description}, nil
}

// description is what this provider lets the user choose and ask.
var description = protocol.Description{
	Model:   &protocol.Option{Type: protocol.OptionString, Values: "models", Description: "Claude model to use"},
	Options: choices,
	Functions: []protocol.Function{
		{Name: "models", Description: "List the models this account can use"},
		{Name: "login", Description: "Sign in with a Claude Pro/Max subscription (OAuth copy-code flow)"},
		{
			Name:        "logout",
			Description: "Remove the Claude subscription tokens stored on this computer",
			Confirm:     "This signs out this external provider locally. It does not revoke tokens at Anthropic or touch other applications.",
		},
		{Name: "account", Description: "Show whether this provider is signed in, without exposing tokens"},
		{Name: "usage", Description: "Show how much of the subscription's limits is used, and when each resets"},
	},
}

// InvokeDialog implements protocol.DialogInvoker.
func (h *Handler) InvokeDialog(ctx context.Context, name string, _ json.RawMessage, dialog protocol.Dialog) (any, error) {
	switch name {
	case "models":
		return h.models(ctx)
	case "login":
		return h.login(ctx, dialog)
	case "logout":
		return h.logout(ctx)
	case "account":
		return h.account()
	case "usage":
		return h.usage(ctx)
	}

	return nil, fmt.Errorf("unknown function %q", name)
}

func (h *Handler) models(ctx context.Context) (protocol.ValuesResult, error) {
	return withAuth(h, ctx, func(using []option.RequestOption) (protocol.ValuesResult, error) {
		result := protocol.ValuesResult{Values: []protocol.Value{}}
		pages := h.client.Models.ListAutoPaging(ctx, sdk.ModelListParams{}, using...)
		for pages.Next() {
			model := pages.Current()
			result.Values = append(result.Values, protocol.Value{Value: model.ID, Label: model.DisplayName, Description: about(model)})
		}
		return result, pages.Err()
	})
}

// Complete implements protocol.Handler.
func (h *Handler) Complete(ctx context.Context, params protocol.CompleteParams, emit, think func(text string)) (protocol.CompleteResult, error) {
	config, err := h.config.with(params.Options)

	if err != nil {
		return protocol.CompleteResult{}, err
	}

	message, first, err := h.answer(ctx, params, config, emit, think)

	if err != nil {
		return protocol.CompleteResult{}, err
	}

	completed := result(message, first)
	asked := params.Messages

	// The API rests after running many tools, and goes on when it has back
	// what it said until then.
	for pauses := 0; message.StopReason == sdk.StopReasonPauseTurn && pauses < mostPauses; pauses++ {
		params.Messages = append(slices.Clip(asked), completed.Message)
		message, first, err = h.answer(ctx, params, config, emit, think)

		if err != nil {
			return protocol.CompleteResult{}, err
		}

		completed = joined(completed, result(message, first))
	}

	for i := range completed.Message.Content {
		block := &completed.Message.Content[i]
		if block.Type == protocol.BlockToolCall {
			block.Name = fromClaudeName(block.Name, params.Tools)
		}
	}
	completed.ContextWindow = h.window(ctx, params.Model)

	return completed, nil
}

// answer asks for the answer to a conversation, and tells it as it comes.
// With it goes how many tokens the model read the first time, since it reads
// the conversation again after each tool the API runs.
func (h *Handler) answer(ctx context.Context, params protocol.CompleteParams, config Config, emit, think func(text string)) (sdk.Message, int64, error) {
	stream, err := h.ask(ctx, params, config)

	// The tools or the instructions are not those the model thought with, as
	// when a session goes on with one more tool. The newest models refuse the
	// whole request for it.
	if err != nil && strings.Contains(err.Error(), changed) {
		h.mu.Lock()
		h.forgetting[params.Model] = true
		h.mu.Unlock()

		stream, err = h.ask(ctx, params, config)
	}

	if err != nil {
		return sdk.Message{}, 0, err
	}
	defer stream.Close()
	message := sdk.Message{}
	first := int64(0)
	finished := false

	for stream.Next() {
		event := stream.Current()
		finished = event.Type == "message_stop"

		if err := message.Accumulate(event); err != nil {
			return sdk.Message{}, 0, err
		}

		switch event := event.AsAny().(type) {
		case sdk.MessageStartEvent:
			first = read(message.Usage)

		case sdk.ContentBlockDeltaEvent:
			switch delta := event.Delta.AsAny().(type) {
			case sdk.TextDelta:
				emit(delta.Text)
			case sdk.ThinkingDelta:
				if delta.Thinking != "" {
					think(delta.Thinking)
				}
			}

		case sdk.ContentBlockStopEvent:
			say(message.Content[event.Index], emit, think)
		}
		if finished {
			break
		}
	}

	if err := stream.Err(); err != nil {
		return sdk.Message{}, 0, classify(ctx, err)
	}

	if err := ctx.Err(); err != nil {
		return sdk.Message{}, 0, err
	}
	if !finished || message.StopReason == "" {
		return sdk.Message{}, 0, protocol.Transient(errors.New("Claude stream ended before message_stop or stop_reason"))
	}

	return message, first, nil
}

func (h *Handler) ask(ctx context.Context, params protocol.CompleteParams, config Config) (*ssestream.Stream[sdk.MessageStreamEventUnion], error) {
	h.mu.Lock()
	forgets := h.forgetting[params.Model]
	h.mu.Unlock()

	request, err := h.request(params, config, forgets)

	if err != nil {
		return nil, err
	}

	names := strings.Join(append([]string{identity}, betas(request, config, params.Messages)...), ",")

	return withAuth(h, ctx, func(using []option.RequestOption) (*ssestream.Stream[sdk.MessageStreamEventUnion], error) {
		stream := h.client.Messages.NewStreaming(ctx, request, append(using, option.WithHeader("anthropic-beta", names))...)
		if err := stream.Err(); err != nil {
			stream.Close()
			return nil, err
		}
		return stream, nil
	})
}

// window returns the context size reported by the API. Successful sizes are
// cached per model. A failed lookup returns zero so the host uses its fallback,
// but can be tried again on a later completion.
func (h *Handler) window(ctx context.Context, model string) int64 {
	h.mu.Lock()
	size, known := h.windows[model]
	h.mu.Unlock()
	if known {
		return size
	}

	// Optional metadata must not keep a completed answer waiting indefinitely.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := withAuth(h, ctx, func(using []option.RequestOption) (*sdk.ModelInfo, error) {
		return h.client.Models.Get(ctx, model, sdk.ModelGetParams{}, using...)
	})
	if err != nil || info.MaxInputTokens <= 0 {
		return 0
	}
	h.mu.Lock()
	h.windows[model] = info.MaxInputTokens
	h.mu.Unlock()
	return info.MaxInputTokens
}

// classify marks the failures worth retrying: the statuses the API documents
// as temporary, and connections that failed or dropped. The SDK has already
// retried these briefly; the host waits longer.
func classify(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}

	var failure *sdk.Error

	if errors.As(err, &failure) {
		switch status := failure.StatusCode; {
		case status == 408, status == 409, status == 429, status >= 500:
			return protocol.Transient(err)

		// The API has no code of its own for a prompt that does not fit, so
		// its message is what tells it apart from other bad requests.
		case status == 413, status == 400 && strings.Contains(strings.ToLower(failure.Error()), "prompt is too long"):
			return protocol.Overflow(err)
		}

		// SSE errors arrive after HTTP 200; status alone says nothing about
		// overload or rate limiting reported inside the stream.
		switch failure.Type() {
		case sdk.ErrorTypeOverloadedError, sdk.ErrorTypeRateLimitError, sdk.ErrorTypeAPIError:
			return protocol.Transient(err)
		}
		return err
	}

	var network net.Error

	if errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) {
		return protocol.Transient(err)
	}

	return err
}

// request is what asks for the answer to a conversation. When it forgets,
// the thinking of before that the API does not take any more is left out.
func (h *Handler) request(params protocol.CompleteParams, config Config, forgets bool) (sdk.MessageNewParams, error) {
	request := sdk.MessageNewParams{
		Model:     params.Model,
		MaxTokens: int64(params.MaxTokens),
		System:    []sdk.TextBlockParam{{Text: "You are Claude Code, Anthropic's official CLI for Claude."}},
		// The host only ever appends to the history, so caching up to the last
		// block makes every request reuse the previous one.
		CacheControl: sdk.NewCacheControlEphemeralParam(),
		OutputConfig: sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(config.Effort)},
		Speed:        sdk.MessageNewParamsSpeed(config.Speed),
	}

	request.CacheControl.TTL = sdk.CacheControlEphemeralTTL(config.CacheTTL)

	if params.MaxTokens == 0 {
		request.MaxTokens = defaultMaxTokens
	}

	if params.System != "" {
		request.System = append(request.System, sdk.TextBlockParam{Text: params.System})
	}

	thinking, err := config.thinking(forgets)

	if err != nil {
		return request, err
	}

	request.Thinking = thinking

	if config.TaskBudget > 0 {
		request.OutputConfig.SetExtraFields(map[string]any{"task_budget": map[string]any{"type": "tokens", "total": config.TaskBudget}})
	}

	if config.Fallback != "" {
		request.SetExtraFields(map[string]any{"fallbacks": config.fallbacks()})
	}

	for _, def := range params.Tools {
		// Preserve the entire schema, as the OpenAI provider does. Reducing it
		// to properties/required loses $defs, additionalProperties and unions.
		var schema map[string]json.RawMessage
		if err := json.Unmarshal(def.Schema, &schema); err != nil {
			return request, fmt.Errorf("tool %s: invalid schema: %w", def.Name, err)
		}
		if schema == nil {
			return request, fmt.Errorf("tool %s: schema must be an object", def.Name)
		}
		if _, given := schema["type"]; !given {
			schema["type"] = json.RawMessage(`"object"`)
		}

		request.Tools = append(request.Tools, sdk.ToolUnionParam{OfTool: &sdk.ToolParam{
			Name:        toClaudeName(def.Name),
			Description: sdk.String(def.Description),
			InputSchema: param.Override[sdk.ToolInputSchemaParam](schema),
			// Large arguments, such as file contents, stream as they are
			// generated. The host validates the arguments before running a tool.
			EagerInputStreaming: sdk.Bool(true),
		}})
	}

	request.Tools = append(request.Tools, config.webTools()...)

	if !config.ParallelTools && len(request.Tools) > 0 {
		request.ToolChoice = sdk.ToolChoiceUnionParam{OfAuto: &sdk.ToolChoiceAutoParam{DisableParallelToolUse: sdk.Bool(true)}}
	}

	// The API leaves out the thinking it does not take, but only when the
	// thinking is adaptive. Otherwise all of it is left out here.
	thinks := !forgets || thinking.OfAdaptive != nil

	for index, message := range params.Messages {
		blocks := blocks(message, params.Messages[index+1:], config, thinks)

		if len(blocks) == 0 {
			continue
		}

		if message.Role == protocol.RoleAssistant {
			request.Messages = append(request.Messages, sdk.NewAssistantMessage(blocks...))
		} else {
			request.Messages = append(request.Messages, sdk.NewUserMessage(blocks...))
		}
	}

	return request, nil
}

// reasoning is the opaque data kept for a thinking block, which the API
// requires back unchanged on later requests.
type reasoning struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// blocks converts a message, given those later than it, with its thinking
// when the request thinks.
func blocks(message protocol.Message, later []protocol.Message, config Config, thinks bool) []sdk.ContentBlockParamUnion {
	var out []sdk.ContentBlockParamUnion

	for index, block := range message.Content {
		switch block.Type {
		case protocol.BlockText:
			// The one that cites its sources went before, as the API gave it.
			if index > 0 && opaqueType(message.Content[index-1]) == citedData {
				continue
			}

			// The images a person gave come before their words, as the API
			// advises; an empty text, with images alone, is not sent.
			for _, image := range block.Images {
				out = append(out, sdk.ContentBlockParamUnion{OfImage: imageParam(image)})
			}

			if block.Text != "" || len(block.Images) == 0 {
				out = append(out, sdk.NewTextBlock(block.Text))
			}

		case protocol.BlockToolCall:
			// The API only accepts an object here, whatever the model sent.
			input := map[string]any{}
			_ = json.Unmarshal(block.Args, &input)

			out = append(out, sdk.NewToolUseBlock(block.ID, input, toClaudeName(block.Name)))

		case protocol.BlockToolResult:
			out = append(out, toolResult(block))

		case protocol.BlockOpaque:
			// Opaque data left by another provider is not ours to read; it
			// decodes to no known type and is skipped.
			var kept reasoning
			_ = json.Unmarshal(block.Data, &kept)

			switch kept.Type {
			case "thinking":
				if thinks {
					out = append(out, sdk.NewThinkingBlock(kept.Signature, kept.Thinking))
				}

			case "redacted_thinking":
				if thinks {
					out = append(out, sdk.NewRedactedThinkingBlock(kept.Data))
				}

			case servedBlock:
				if config.goesBack(block.Data, message, later) {
					out = append(out, given(block.Data))
				}

			case searchedBlock, fetchedBlock, fallbackBlock:
				out = append(out, given(block.Data))

			case citedData:
				var text cited
				_ = json.Unmarshal(block.Data, &text)

				for _, piece := range text.Blocks {
					out = append(out, given(piece))
				}
			}
		}
	}

	return out
}

// given is a block that goes back to the API as it gave it.
func given(raw json.RawMessage) sdk.ContentBlockParamUnion {
	return param.Override[sdk.ContentBlockParamUnion](raw)
}

// toolResult converts a tool's result: its text, then the images it shows.
func toolResult(block protocol.Block) sdk.ContentBlockParamUnion {
	result := sdk.NewToolResultBlock(block.ID, block.Text, block.IsError)

	for _, image := range block.Images {
		content := sdk.ToolResultBlockParamContentUnion{OfImage: imageParam(image)}
		result.OfToolResult.Content = append(result.OfToolResult.Content, content)
	}

	return result
}

// imageParam converts an image, which goes to the API as base64.
func imageParam(image protocol.Image) *sdk.ImageBlockParam {
	source := sdk.Base64ImageSourceParam{
		Data:      base64.StdEncoding.EncodeToString(image.Data),
		MediaType: sdk.Base64ImageSourceMediaType(image.MediaType),
	}

	return &sdk.ImageBlockParam{Source: sdk.ImageBlockParamSourceUnion{OfBase64: &source}}
}
