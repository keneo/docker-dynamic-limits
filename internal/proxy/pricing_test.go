package proxy

import (
	"strings"
	"testing"
)

// cost runs a response through the tracker's billing and returns the charge
// in micro-cents.
func cost(t *testing.T, body, contentType string) int64 {
	t.Helper()
	st := NewSpendingTracker(nil)
	act := st.trackSpendingWithActivity("c1", "api.anthropic.com", "/v1/messages", "POST", nil, []byte(body), contentType, 200, 1)
	return act.CostMicro
}

func TestAnthropicListPriceBilling(t *testing.T) {
	// Opus 5.5: $4 in, $20 out, $5 5m write, $8 1h write, $0.20 cache read.
	opus := `"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":2000,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":1500,"ephemeral_1h_input_tokens":500},"cache_read_input_tokens":10000`
	base := int64(100 * (1000*4 + 500*20 + 1500*5 + 500*8 + 10000*0.2)) // 2,750,000

	cases := []struct {
		name, body string
		want       int64
	}{
		{"cache write by TTL and read",
			`{"model":"claude-opus-5-5","usage":{` + opus + `}}`, base},
		{"fast mode doubles every token category",
			`{"model":"claude-opus-5-5","usage":{` + opus + `,"speed":"fast"}}`, 2 * base},
		{"us inference 1.1x",
			`{"model":"claude-opus-5-5","usage":{` + opus + `,"inference_geo":"us"}}`, base * 11 / 10},
		{"global inference list price",
			`{"model":"claude-opus-5-5","usage":{` + opus + `,"inference_geo":"global"}}`, base},
		{"cache write without TTL breakdown is 5-minute",
			`{"model":"claude-sonnet-5-5","usage":{"input_tokens":10,"output_tokens":100,"cache_creation_input_tokens":2000}}`,
			100 * (10*2 + 100*10 + 2000*2.5)},
		{"default cache multipliers (Haiku 4.5) and web search",
			`{"model":"claude-haiku-4-5-20251001","usage":{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":1000,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":1000},"cache_creation_input_tokens":1000,` +
				`"server_tool_use":{"web_search_requests":3}}}`,
			100*(1000*1+100*5+1000*0.1+1000*2) + 3*1_000_000},
		{"Haiku 5.5 prompt of exactly 100K (cache included) stays on base price",
			`{"model":"claude-haiku-5-5","usage":{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":99000}}`,
			100 * (1000*0.1 + 100*0.5 + 99000*0.01)},
		{"Haiku 5.5 prompt over 100K counting cache reads pays long-prompt price",
			`{"model":"claude-haiku-5-5","usage":{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":99500}}`,
			100 * (1000*0.5 + 100*2.5 + 99500*0.05)},
		{"Haiku 5.5 long-prompt cache write",
			`{"model":"claude-haiku-5-5","usage":{"input_tokens":200000,"output_tokens":0,"cache_creation_input_tokens":1000}}`,
			100 * (200000*0.5 + 1000*0.625)},
		{"unknown model default price",
			`{"model":"claude-opus-4-9","usage":{"input_tokens":1000,"output_tokens":1000}}`,
			100 * (1000*10 + 1000*30)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cost(t, tc.body, "application/json"); got != tc.want {
				t.Errorf("cost = %d micro-cents, want %d", got, tc.want)
			}
		})
	}
}

func TestAnthropicStreamBillingWithCache(t *testing.T) {
	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"model":"claude-sonnet-5-5","usage":{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":1}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":300,"server_tool_use":{"web_search_requests":1}}}`,
		``,
	}, "\n")
	want := int64(100*(10*2+300*10+2000*2.5+5000*0.1)) + 1_000_000
	if got := cost(t, stream, "text/event-stream"); got != want {
		t.Errorf("streamed cost = %d, want %d", got, want)
	}
}

func TestMatchModel(t *testing.T) {
	cases := map[string]string{
		"claude-opus-4-8":           "claude-opus-4-8",
		"claude-opus-4-20250514":    "claude-opus-4",
		"claude-opus-4-9":           "",
		"claude-haiku-5-5-20261101": "claude-haiku-5-5",
		"claude-sonnet-5":           "claude-sonnet-5",
		"claude-sonnet-5-5":         "claude-sonnet-5-5",
		"CLAUDE-FABLE-5-2":          "claude-fable-5-2",
		"claude-3-haiku-20240307":   "claude-3-haiku",
		"gpt-4o-2024-08-06":         "gpt-4o",
		"gpt-4o-mini-2024-07-18":    "gpt-4o-mini",
		"gpt-4-0613":                "gpt-4",
		"gpt-4-turbo-2024-04-09":    "gpt-4-turbo",
		"gpt-4.1":                   "",
	}
	for model, want := range cases {
		if got := matchModel(model, defaultPriceKeys); got != want {
			t.Errorf("matchModel(%q) = %q, want %q", model, got, want)
		}
	}
}
