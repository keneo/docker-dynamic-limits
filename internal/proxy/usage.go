package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"strings"
)

// OpenRouterHost is the OpenRouter API host. Unlike Anthropic and OpenAI it
// is billed from the cost OpenRouter reports in each response (usage.cost,
// in USD credits) rather than from the per-model token price table.
const OpenRouterHost = "openrouter.ai"

// openRouterFallbackPricing is charged when an OpenRouter response carries
// tokens but no usage.cost: deliberately high ($15 / $75 per million input /
// output tokens), so a missing cost never makes a request cheap.
var openRouterFallbackPricing = ModelPricing{InputPerToken: 1500, OutputPerToken: 7500}

// usageInfo is what a provider response says about a request's usage.
type usageInfo struct {
	Model        string
	InputTokens  int64
	OutputTokens int64
	// CostUSD is the provider-reported cost (OpenRouter usage.cost), nil when absent or null.
	CostUSD *float64
}

// usageFields covers Anthropic (input/output_tokens), OpenAI
// (prompt/completion_tokens) and OpenRouter (cost) usage objects.
type usageFields struct {
	PromptTokens     int64    `json:"prompt_tokens"`
	CompletionTokens int64    `json:"completion_tokens"`
	InputTokens      int64    `json:"input_tokens"`
	OutputTokens     int64    `json:"output_tokens"`
	Cost             *float64 `json:"cost"`
}

// usageEnvelope is a JSON response body or one streamed event. Anthropic
// streams carry the model and input tokens in message_start (message.usage)
// and cumulative output tokens in message_delta (usage); OpenAI-style streams
// carry usage in the last chunk.
type usageEnvelope struct {
	Model   string       `json:"model"`
	Usage   *usageFields `json:"usage"`
	Message *struct {
		Model string       `json:"model"`
		Usage *usageFields `json:"usage"`
	} `json:"message"`
}

func (u *usageInfo) merge(f *usageFields) {
	if f == nil {
		return
	}
	if in := f.InputTokens + f.PromptTokens; in > u.InputTokens {
		u.InputTokens = in
	}
	if out := f.OutputTokens + f.CompletionTokens; out > u.OutputTokens {
		u.OutputTokens = out
	}
	if f.Cost != nil {
		c := *f.Cost
		u.CostUSD = &c
	}
}

func (u *usageInfo) add(e *usageEnvelope) {
	if u.Model == "" {
		u.Model = e.Model
	}
	if e.Message != nil {
		if u.Model == "" {
			u.Model = e.Message.Model
		}
		u.merge(e.Message.Usage)
	}
	u.merge(e.Usage)
}

// parseUsage extracts usage from a response body: a JSON document, or a
// server-sent event stream (text/event-stream), whose data lines are scanned
// for usage. ok is false when nothing could be parsed.
func parseUsage(body []byte, contentType string) (u usageInfo, ok bool) {
	if strings.HasPrefix(strings.ToLower(contentType), "text/event-stream") {
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := sc.Bytes()
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			data := bytes.TrimSpace(line[len("data:"):])
			var e usageEnvelope
			if json.Unmarshal(data, &e) == nil {
				u.add(&e)
				ok = true
			}
		}
		return u, ok
	}
	var e usageEnvelope
	if json.Unmarshal(body, &e) != nil {
		return u, false
	}
	u.add(&e)
	return u, true
}

// usdToMicroCents converts a USD amount to micro-cents (1 USD = 100 cents =
// 1e8 micro-cents).
func usdToMicroCents(usd float64) int64 {
	if usd <= 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return 0
	}
	return int64(math.Round(usd * 1e8))
}
