package claude

import (
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
)

// about says what a model takes, for a person to choose it and its options.
// What the API does not say is left out.
func about(model sdk.ModelInfo) string {
	var details struct {
		MaxInputTokens int64  `json:"max_input_tokens"`
		MaxTokens      int64  `json:"max_tokens"`
		Lifecycle      string `json:"lifecycle"`
		RetiresAt      string `json:"retires_at"`
		Capabilities   struct {
			Effort   map[string]json.RawMessage `json:"effort"`
			Thinking struct {
				Types map[string]json.RawMessage `json:"types"`
			} `json:"thinking"`
		} `json:"capabilities"`
	}

	_ = json.Unmarshal([]byte(model.RawJSON()), &details)

	var said []string

	if details.MaxInputTokens > 0 {
		said = append(said, "context "+tokens(details.MaxInputTokens))
	}

	if details.MaxTokens > 0 {
		said = append(said, "answer "+tokens(details.MaxTokens))
	}

	if taken := supported(details.Capabilities.Effort, efforts); taken != "" {
		said = append(said, "effort "+taken)
	}

	if taken := supported(details.Capabilities.Thinking.Types, thinkings); taken != "" {
		said = append(said, "thinking "+taken)
	}

	if details.Lifecycle == "deprecated" {
		deprecated := "deprecated"

		if day, _, ok := strings.Cut(details.RetiresAt, "T"); ok {
			deprecated += ", retires on " + day
		}

		said = append(said, deprecated)
	}

	return strings.Join(said, "; ")
}

// supported lists those of the values a model takes.
func supported(capabilities map[string]json.RawMessage, values []string) string {
	var out []string

	for _, value := range values {
		var capability struct {
			Supported bool `json:"supported"`
		}

		if json.Unmarshal(capabilities[value], &capability) == nil && capability.Supported {
			out = append(out, value)
		}
	}

	return strings.Join(out, ", ")
}

// tokens writes a count as a person says it, such as 272k or 1M.
func tokens(count int64) string {
	switch {
	case count >= 1_000_000 && count%100_000 == 0:
		return fmt.Sprintf("%gM", float64(count)/1_000_000)
	case count >= 1_000:
		return fmt.Sprintf("%dk", count/1_000)
	}

	return fmt.Sprint(count)
}
