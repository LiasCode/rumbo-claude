package claude

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"rumbo-claude/protocol"
)

// Config is what a person can choose, for the provider or for one request.
// The API decides on each value that is empty. It contains no secrets:
// tokens belong to this provider, not the host.
//
// What an organization pays for apart, such as the Priority Tier or the
// region requests are processed in, is not of a subscription, so it is not
// here.
type Config struct {
	Effort          string `json:"effort"`
	Thinking        string `json:"thinking"`
	ThinkingBudget  int64  `json:"thinking_budget"`
	ThinkingDisplay string `json:"thinking_display"`
	Speed           string `json:"speed"`
	Fallback        string `json:"fallback"`
	TaskBudget      int64  `json:"task_budget"`
	CacheTTL        string `json:"cache_ttl"`
	ParallelTools   bool   `json:"parallel_tools"`

	WebSearch         bool   `json:"web_search"`
	WebFetch          bool   `json:"web_fetch"`
	WebMaxUses        int64  `json:"web_max_uses"`
	WebFetchTokens    int64  `json:"web_fetch_tokens"`
	WebDomains        string `json:"web_domains"`
	WebBlockedDomains string `json:"web_blocked_domains"`
	WebCountry        string `json:"web_country"`
}

// defaultPage is how many tokens of a page the model reads unless a person
// says otherwise. Without a limit one page can fill most of the context, and
// every request after it pays for that again.
const defaultPage = 25_000

// defaults is the configuration of a provider nobody configured.
var defaults = Config{ParallelTools: true, WebFetchTokens: defaultPage}

// efforts are the reasoning efforts the API accepts, and thinkings the ways
// to think. Which of them a model takes depends on the model.
var (
	efforts   = []string{"low", "medium", "high", "xhigh", "max"}
	thinkings = []string{"adaptive", "between_tools", "disabled", "enabled"}
)

// What the API has in preview, by the name a request that uses it says.
const (
	fallbackBeta   = "server-side-fallback-2026-07-01"
	fastBeta       = "fast-mode-2026-02-01"
	taskBudgetBeta = "task-budgets-2026-03-13"
	updatesBeta    = "thinking-display-updates-2026-08-18"
	titlesBeta     = "thinking-display-titles-2026-12-01"
	bindingBeta    = "thinking-binding-controls-2026-08-01"
)

var (
	none  = json.RawMessage(`""`)
	zero  = json.RawMessage(`0`)
	never = json.RawMessage(`false`)
)

// choices are the options, as a person is told of them.
var choices = []protocol.Option{
	{
		Name: "effort", Type: protocol.OptionString, Enum: efforts, Default: none,
		Description: "How much the model thinks and how thorough it is. Empty, the model's own default applies.",
	},
	{
		Name: "thinking", Type: protocol.OptionString, Enum: thinkings, Default: none,
		Description: "Whether the model thinks before it answers: adaptive, as much as it sees fit; between_tools, only to tell its progress; disabled; or enabled, with thinking_budget, for the models from before adaptive. The list of models says which each takes. Empty, the model's own default applies.",
	},
	{
		Name: "thinking_budget", Type: protocol.OptionNumber, Default: zero,
		Description: "How many tokens the model can think with when thinking is enabled: 1024 or more, and fewer than an answer can have",
	},
	{
		Name: "thinking_display", Type: protocol.OptionString, Enum: []string{"summarized", "updates", "titles", "omitted"}, Default: none,
		Description: "Shows what the model thinks while it works: summarized; updates, its notes on the way from one tool to the next; titles, a line for each thing it goes through; or omitted, nothing. Empty, the model's own default applies: the newest show nothing.",
	},
	{
		Name: "speed", Type: protocol.OptionString, Enum: []string{"standard", "fast"}, Default: none,
		Description: "fast writes the answer up to 2.5 times faster, on the models that have it. It is not part of the subscription: Anthropic charges it to your usage credits. Empty, standard.",
	},
	{
		Name: "fallback", Type: protocol.OptionString, Default: none,
		Description: "Who answers when the model declines for safety: default, the models Anthropic picks, or up to three of your own, separated by commas. Empty, nobody does.",
	},
	{
		Name: "task_budget", Type: protocol.OptionNumber, Default: zero,
		Description: "How many tokens the model plans each task for, 20000 or more, with its tool calls and their results. It is told how many are left, and wraps up as they run out. 0, it is told of none.",
	},
	{
		Name: "cache_ttl", Type: protocol.OptionString, Enum: []string{"5m", "1h"}, Default: none,
		Description: "How long the API keeps a conversation in its cache after each request. 1h costs more to write. Empty, 5m.",
	},
	{
		Name: "parallel_tools", Type: protocol.OptionBoolean, Default: json.RawMessage(`true`),
		Description: "Whether the model can call several tools at once",
	},
	{
		Name: "web_search", Type: protocol.OptionBoolean, Default: never,
		Description: "Whether the model can search the web. Anthropic runs the searches.",
	},
	{
		Name: "web_fetch", Type: protocol.OptionBoolean, Default: never,
		Description: "Whether the model can read the pages whose address is in the conversation, or was in a search. Anthropic brings them.",
	},
	{
		Name: "web_max_uses", Type: protocol.OptionNumber, Default: zero,
		Description: "How many times an answer can search the web, and how many pages it can read. 0, no limit.",
	},
	{
		Name: "web_fetch_tokens", Type: protocol.OptionNumber, Default: json.RawMessage(strconv.Itoa(defaultPage)),
		Description: "About how many tokens of each page the model reads at most. 0, no limit: a long page can then fill most of the context.",
	},
	{
		Name: "web_domains", Type: protocol.OptionString, Default: none,
		Description: "The only sites the model looks in, separated by commas, such as docs.rs,go.dev. Empty, all of them.",
	},
	{
		Name: "web_blocked_domains", Type: protocol.OptionString, Default: none,
		Description: "The sites the model does not look in, separated by commas",
	},
	{
		Name: "web_country", Type: protocol.OptionString, Default: none,
		Description: "Your country, for what a search finds near you: its code of two letters, such as ES. Empty, the service is not told.",
	},
}

// with returns the configuration with the options of a request over it.
// Older hosts can send an explicit empty default. It inherits what is
// configured just like an omitted option.
func (c Config) with(options json.RawMessage) (Config, error) {
	if len(options) == 0 {
		return c, nil
	}

	var given map[string]json.RawMessage

	if err := json.Unmarshal(options, &given); err != nil {
		return c, fmt.Errorf("invalid options: %w", err)
	}

	maps.DeleteFunc(given, func(_ string, value json.RawMessage) bool {
		return string(value) == `""` || string(value) == "null"
	})

	chosen, err := json.Marshal(given)

	if err != nil {
		return c, err
	}

	decoder := json.NewDecoder(bytes.NewReader(chosen))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid options: %w", err)
	}

	return c, nil
}

// thinking says how the model thinks, or nothing when nobody chose it. When
// the request forgets, it says to leave out the thinking of before that the
// API does not take any more, which only the adaptive kind can.
func (c Config) thinking(forgets bool) (sdk.ThinkingConfigParamUnion, error) {
	switch c.Thinking {
	case "", "adaptive":
		if c.Thinking == "" && c.ThinkingDisplay == "" && !forgets {
			return sdk.ThinkingConfigParamUnion{}, nil
		}

		adaptive := sdk.ThinkingConfigAdaptiveParam{Display: sdk.ThinkingConfigAdaptiveDisplay(c.ThinkingDisplay)}

		if forgets {
			adaptive.SetExtraFields(map[string]any{"block_binding": map[string]string{"prefix_mismatch_behavior": "drop_block"}})
		}

		return sdk.ThinkingConfigParamUnion{OfAdaptive: &adaptive}, nil

	case "enabled":
		if c.ThinkingBudget == 0 {
			return sdk.ThinkingConfigParamUnion{}, errors.New("thinking is enabled without tokens to think with: set thinking_budget, or choose adaptive on a model that takes it")
		}

		enabled := sdk.ThinkingConfigEnabledParam{BudgetTokens: c.ThinkingBudget, Display: sdk.ThinkingConfigEnabledDisplay(c.ThinkingDisplay)}

		return sdk.ThinkingConfigParamUnion{OfEnabled: &enabled}, nil

	// These have nothing to show.
	case "between_tools":
		between := sdk.NewThinkingConfigBetweenToolsParam()

		return sdk.ThinkingConfigParamUnion{OfBetweenTools: &between}, nil

	case "disabled":
		disabled := sdk.NewThinkingConfigDisabledParam()

		return sdk.ThinkingConfigParamUnion{OfDisabled: &disabled}, nil
	}

	return sdk.ThinkingConfigParamUnion{}, fmt.Errorf("thinking is one of %s, or empty, not %q", strings.Join(thinkings, ", "), c.Thinking)
}

// fallbacks says who answers in place of a model that declines.
func (c Config) fallbacks() any {
	if c.Fallback == "default" {
		return c.Fallback
	}

	var models []map[string]string

	for _, model := range listed(c.Fallback) {
		models = append(models, map[string]string{"model": model})
	}

	return models
}

// betas names what the API has in preview that a request uses.
func betas(request sdk.MessageNewParams, config Config, messages []protocol.Message) []string {
	// The mark another model left is taken back only with the preview, also
	// when none can take over any more.
	fellBack := slices.ContainsFunc(messages, func(message protocol.Message) bool {
		return slices.ContainsFunc(message.Content, func(block protocol.Block) bool { return opaqueType(block) == fallbackBlock })
	})

	display := ""
	binds := false

	if adaptive := request.Thinking.OfAdaptive; adaptive != nil {
		display = string(adaptive.Display)
		binds = len(adaptive.ExtraFields()) > 0
	} else if enabled := request.Thinking.OfEnabled; enabled != nil {
		display = string(enabled.Display)
	}

	var used []string

	for _, beta := range []struct {
		name   string
		isUsed bool
	}{
		{fallbackBeta, config.Fallback != "" || fellBack},
		{fastBeta, config.Speed == "fast"},
		{taskBudgetBeta, config.TaskBudget > 0},
		{updatesBeta, display == "updates"},
		{titlesBeta, display == "titles"},
		{bindingBeta, binds},
	} {
		if beta.isUsed {
			used = append(used, beta.name)
		}
	}

	return used
}

// listed returns the names in a text that separates them with commas.
func listed(names string) []string {
	var out []string

	for name := range strings.SplitSeq(names, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}

	return out
}
