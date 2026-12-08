package proxy

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ModelPricing is a model's list price in USD per million tokens. Zero cache
// prices fall back to Anthropic's standard multipliers of Input (5-minute
// write 1.25×, 1-hour write 2×, read 0.1×).
type ModelPricing struct {
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheWrite5m float64 `json:"cache_write_5m,omitempty"`
	CacheWrite1h float64 `json:"cache_write_1h,omitempty"`
	CacheRead    float64 `json:"cache_read,omitempty"`
	// Fast mode (usage.speed == "fast") input and output prices; cache
	// prices scale with input by the same factor. 0 = list prices.
	FastInput  float64 `json:"fast_input,omitempty"`
	FastOutput float64 `json:"fast_output,omitempty"`
	// LongPrompt applies to a whole request whose prompt (input + cache
	// write + cache read tokens) exceeds LongPromptThreshold tokens.
	LongPromptThreshold int64         `json:"long_prompt_threshold,omitempty"`
	LongPrompt          *ModelPricing `json:"long_prompt,omitempty"`
}

// Per-request charges outside the token prices.
const (
	webSearchMicroCents = 1_000_000 // $10 per 1,000 searches
	usGeoMultiplier     = 1.1       // inference_geo "us": all token categories
)

// defaultUnknownPricing is charged for a model missing from the price table:
// deliberately high, so an unknown model is never cheap.
var defaultUnknownPricing = ModelPricing{Input: 10, Output: 30}

// defaultPrices returns the built-in price table (USD per million tokens;
// Anthropic list prices from platform.claude.com/docs/en/about-claude/pricing).
func defaultPrices() map[string]ModelPricing {
	fable52 := ModelPricing{Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.20, FastInput: 16, FastOutput: 80}
	fable51 := ModelPricing{Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 0.25}
	fable5 := ModelPricing{Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 1}
	opus4 := ModelPricing{Input: 5, Output: 25}
	sonnet4 := ModelPricing{Input: 3, Output: 15}
	return map[string]ModelPricing{
		// OpenAI (cached input is not discounted)
		"gpt-4":         {Input: 30, Output: 60},
		"gpt-4-turbo":   {Input: 10, Output: 30},
		"gpt-4o":        {Input: 2.5, Output: 10},
		"gpt-4o-mini":   {Input: 0.15, Output: 0.6},
		"gpt-3.5-turbo": {Input: 0.5, Output: 1.5},

		// Anthropic
		"claude-fable-5-2":  fable52,
		"claude-mythos-5-2": fable52,
		"claude-fable-5-1":  fable51,
		"claude-mythos-5-1": fable51,
		"claude-fable-5":    fable5,
		"claude-mythos-5":   fable5,
		"claude-opus-5-5":   {Input: 4, Output: 20, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.20, FastInput: 8, FastOutput: 40},
		"claude-opus-5":     {Input: 5, Output: 25, FastInput: 10, FastOutput: 50},
		"claude-opus-4-8":   opus4,
		"claude-opus-4-7":   opus4,
		"claude-opus-4-6":   opus4,
		"claude-opus-4-5":   opus4,
		"claude-opus-4-1":   {Input: 15, Output: 75},
		"claude-opus-4":     {Input: 15, Output: 75},
		"claude-sonnet-5-5": {Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.10},
		"claude-sonnet-5":   {Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.20},
		"claude-sonnet-4-6": sonnet4,
		"claude-sonnet-4-5": sonnet4,
		"claude-sonnet-4":   sonnet4,
		"claude-haiku-5-5": {Input: 0.10, Output: 0.50, CacheWrite5m: 0.125, CacheWrite1h: 0.20, CacheRead: 0.01,
			LongPromptThreshold: 100_000,
			LongPrompt:          &ModelPricing{Input: 0.50, Output: 2.50, CacheWrite5m: 0.625, CacheWrite1h: 1, CacheRead: 0.05}},
		"claude-haiku-4-5": {Input: 1, Output: 5},
		"claude-3-opus":    {Input: 15, Output: 75},
		"claude-3-sonnet":  {Input: 3, Output: 15},
		"claude-3-haiku":   {Input: 0.25, Output: 1.25},
	}
}

// dateSuffix matches what may follow a price-table key in a model id: a
// snapshot date (-20251001, -0613, -2024-08-06) or -latest.
var dateSuffix = regexp.MustCompile(`^(-\d{8}|-\d{4}(-\d{2}-\d{2})?|-latest)?$`)

// matchModel returns the key of keys that model names: the key itself or
// the key followed by a snapshot date. The longest match wins, so
// claude-opus-4-8 never resolves to claude-opus-4, and an unknown
// claude-opus-4-9 resolves to nothing. "" when there is no match.
func matchModel(model string, keys []string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	best := ""
	for _, k := range keys {
		if len(k) > len(best) && strings.HasPrefix(model, k) && dateSuffix.MatchString(model[len(k):]) {
			best = k
		}
	}
	return best
}

var defaultPriceKeys = func() []string {
	var keys []string
	for k := range defaultPrices() {
		keys = append(keys, k)
	}
	return keys
}()

// normalizeModelName maps a model id to its built-in price-table key, or
// returns it lowercased when there is none.
func normalizeModelName(model string) string {
	if k := matchModel(model, defaultPriceKeys); k != "" {
		return k
	}
	return strings.ToLower(model)
}

// tokenUsage is what a response reports about a request's billable usage.
type tokenUsage struct {
	Input        int64 // uncached input tokens
	Output       int64
	CacheWrite5m int64
	CacheWrite1h int64
	CacheRead    int64
	WebSearches  int64
	Fast         bool // usage.speed == "fast"
	USGeo        bool // usage.inference_geo == "us"
}

func (u tokenUsage) prompt() int64 { return u.Input + u.CacheWrite5m + u.CacheWrite1h + u.CacheRead }

// costMicroCents returns what a request costs at list price, in micro-cents
// (1 USD = 1e8), and a short description of how it was priced.
func (p ModelPricing) costMicroCents(u tokenUsage) (int64, string) {
	var notes []string
	if p.LongPrompt != nil && p.LongPromptThreshold > 0 && u.prompt() > p.LongPromptThreshold {
		p = *p.LongPrompt
		notes = append(notes, "long prompt")
	}
	in, out := p.Input, p.Output
	write5m, write1h, read := p.CacheWrite5m, p.CacheWrite1h, p.CacheRead
	if write5m == 0 {
		write5m = 1.25 * in
	}
	if write1h == 0 {
		write1h = 2 * in
	}
	if read == 0 {
		read = 0.1 * in
	}
	if u.Fast && p.FastInput > 0 {
		f := p.FastInput / in
		in, out = p.FastInput, p.FastOutput
		write5m, write1h, read = write5m*f, write1h*f, read*f
		notes = append(notes, "fast")
	}
	// USD per million tokens → micro-cents per token: × 1e8 / 1e6.
	tokens := 100 * (float64(u.Input)*in + float64(u.Output)*out +
		float64(u.CacheWrite5m)*write5m + float64(u.CacheWrite1h)*write1h + float64(u.CacheRead)*read)
	if u.USGeo {
		tokens *= usGeoMultiplier
		notes = append(notes, "us geo")
	}
	total := int64(math.Round(tokens)) + u.WebSearches*webSearchMicroCents
	if u.WebSearches > 0 {
		notes = append(notes, fmt.Sprintf("%d web searches", u.WebSearches))
	}
	return total, strings.Join(notes, ", ")
}

// CalculateSpendingMicroCents returns the cost in micro-cents of a request
// with the given uncached input and output tokens.
func CalculateSpendingMicroCents(inputTokens, outputTokens int64, pricing ModelPricing) int64 {
	c, _ := pricing.costMicroCents(tokenUsage{Input: inputTokens, Output: outputTokens})
	return c
}
