package claude

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"rumbo-claude/protocol"
)

// The tools the API runs itself, and the blocks they leave in an answer.
const (
	webSearch = "web_search"
	webFetch  = "web_fetch"

	servedBlock   = "server_tool_use"
	searchedBlock = "web_search_tool_result"
	fetchedBlock  = "web_fetch_tool_result"
)

// fallbackBlock is the mark of where another model took over an answer.
const fallbackBlock = "fallback"

// citedData is the type of the opaque data that holds a text with what it
// cites, as the API gave it. The text after it is the same one, for whoever
// reads it. rumbo's own provider of the Claude API keeps it the same way.
const citedData = "anthropic.cited"

type cited struct {
	Type   string            `json:"type"`
	Blocks []json.RawMessage `json:"blocks"`
}

// webTools returns the tools the API runs that were chosen. They are of the
// versions that bring what they find as it is: the later ones run code of
// the model's to sift it, in a container that each request would have to
// name.
func (c Config) webTools() []sdk.ToolUnionParam {
	var tools []sdk.ToolUnionParam

	if c.WebSearch {
		search := sdk.WebSearchTool20250305Param{AllowedDomains: listed(c.WebDomains), BlockedDomains: listed(c.WebBlockedDomains)}

		if c.WebMaxUses > 0 {
			search.MaxUses = sdk.Int(c.WebMaxUses)
		}

		if c.WebCountry != "" {
			search.UserLocation = sdk.UserLocationParam{Country: sdk.String(c.WebCountry)}
		}

		tools = append(tools, sdk.ToolUnionParam{OfWebSearchTool20250305: &search})
	}

	if c.WebFetch {
		fetch := sdk.WebFetchTool20250910Param{AllowedDomains: listed(c.WebDomains), BlockedDomains: listed(c.WebBlockedDomains)}

		if c.WebMaxUses > 0 {
			fetch.MaxUses = sdk.Int(c.WebMaxUses)
		}

		if c.WebFetchTokens > 0 {
			fetch.MaxContentTokens = sdk.Int(c.WebFetchTokens)
		}

		tools = append(tools, sdk.ToolUnionParam{OfWebFetchTool20250910: &fetch})
	}

	return tools
}

// goesBack reports whether the call of a tool the API runs goes back to it.
// One that has its result does. The API runs one that has none as it goes on
// with the answer, once it has the results of the calls the model made along
// with it. It refuses the request when the person said something by then, or
// the tool is not there any more, and the call is left out.
func (c Config) goesBack(call json.RawMessage, message protocol.Message, later []protocol.Message) bool {
	var served struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}

	_ = json.Unmarshal(call, &served)

	for _, message := range append([]protocol.Message{message}, later...) {
		for _, block := range message.Content {
			var found struct {
				ToolUseID string `json:"tool_use_id"`
			}

			if block.Type == protocol.BlockOpaque && json.Unmarshal(block.Data, &found) == nil && found.ToolUseID == served.ID {
				return true
			}
		}
	}

	isOffered := (served.Name == webSearch && c.WebSearch) || (served.Name == webFetch && c.WebFetch)

	if !isOffered || len(later) > 1 {
		return false
	}

	return len(later) == 0 || !slices.ContainsFunc(later[0].Content, func(block protocol.Block) bool {
		return block.Type != protocol.BlockToolResult
	})
}

// sources writes the pages a text is from, as links after it.
func sources(citations []sdk.TextCitationUnion) string {
	var links []string

	for _, citation := range citations {
		if citation.URL == "" {
			continue
		}

		site := citation.URL

		if page, err := url.Parse(citation.URL); err == nil && page.Host != "" {
			site = strings.TrimPrefix(page.Hostname(), "www.")
		}

		if link := "[" + site + "](" + citation.URL + ")"; !slices.Contains(links, link) {
			links = append(links, link)
		}
	}

	if len(links) == 0 {
		return ""
	}

	return " (" + strings.Join(links, ", ") + ")"
}

// told says what the model does on the web, by its call of a tool the API
// runs, for a person to read.
func told(call sdk.ContentBlockUnion) string {
	var input struct {
		Query string `json:"query"`
		URL   string `json:"url"`
	}

	_ = json.Unmarshal(call.Input, &input)

	switch {
	case call.Name == webSearch && input.Query != "":
		return "web search: " + input.Query + "\n"
	case call.Name == webFetch && input.URL != "":
		return "web page: " + input.URL + "\n"
	}

	return ""
}
