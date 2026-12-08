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
var openRouterFallbackPricing = ModelPricing{Input: 15, Output: 75}

// usageInfo is what a provider response says about a request's usage.
type usageInfo struct {
	Model        string
	InputTokens  int64 // Anthropic: uncached input only; OpenAI: all prompt tokens
	OutputTokens int64
	// Anthropic prompt cache: tokens written (5-minute and 1-hour TTL) and read.
	CacheWriteTokens int64
	CacheWrite1h     int64 // part of CacheWriteTokens written with the 1-hour TTL
	CacheReadTokens  int64
	WebSearches      int64
	Speed            string // "fast" for fast mode
	InferenceGeo     string // "us" for US-only inference
	// CostUSD is the provider-reported cost (OpenRouter usage.cost), nil when absent or null.
	CostUSD *float64
}

// tokens returns the billable usage for the price table.
func (u usageInfo) tokens() tokenUsage {
	w1h := u.CacheWrite1h
	if w1h > u.CacheWriteTokens {
		w1h = u.CacheWriteTokens
	}
	return tokenUsage{
		Input:        u.InputTokens,
		Output:       u.OutputTokens,
		CacheWrite5m: u.CacheWriteTokens - w1h,
		CacheWrite1h: w1h,
		CacheRead:    u.CacheReadTokens,
		WebSearches:  u.WebSearches,
		Fast:         u.Speed == "fast",
		USGeo:        u.InferenceGeo == "us",
	}
}

// usageFields covers Anthropic (input/output/cache tokens, server tools,
// speed, inference_geo), OpenAI (prompt/completion_tokens) and OpenRouter
// (cost) usage objects.
type usageFields struct {
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	ServerToolUse *struct {
		WebSearchRequests int64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
	Speed        string   `json:"speed"`
	InferenceGeo string   `json:"inference_geo"`
	Cost         *float64 `json:"cost"`
}

// usageEnvelope is a JSON response body or one streamed event. Anthropic
// streams carry the model and input tokens in message_start (message.usage)
// and cumulative counts in message_delta (usage); OpenAI-style streams carry
// usage in the last chunk.
type usageEnvelope struct {
	Model   string       `json:"model"`
	Usage   *usageFields `json:"usage"`
	Message *struct {
		Model string       `json:"model"`
		Usage *usageFields `json:"usage"`
	} `json:"message"`
}

func maxInto(dst *int64, v int64) {
	if v > *dst {
		*dst = v
	}
}

// merge folds one usage object in. Streamed counts are cumulative, so each
// field keeps its highest value.
func (u *usageInfo) merge(f *usageFields) {
	if f == nil {
		return
	}
	maxInto(&u.InputTokens, f.InputTokens+f.PromptTokens)
	maxInto(&u.OutputTokens, f.OutputTokens+f.CompletionTokens)
	write := f.CacheCreationInputTokens
	if f.CacheCreation != nil {
		if s := f.CacheCreation.Ephemeral5m + f.CacheCreation.Ephemeral1h; s > write {
			write = s
		}
		maxInto(&u.CacheWrite1h, f.CacheCreation.Ephemeral1h)
	}
	maxInto(&u.CacheWriteTokens, write)
	maxInto(&u.CacheReadTokens, f.CacheReadInputTokens)
	if f.ServerToolUse != nil {
		maxInto(&u.WebSearches, f.ServerToolUse.WebSearchRequests)
	}
	if f.Speed != "" {
		u.Speed = f.Speed
	}
	if f.InferenceGeo != "" {
		u.InferenceGeo = f.InferenceGeo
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
