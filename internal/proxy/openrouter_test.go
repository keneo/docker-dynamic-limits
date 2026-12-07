package proxy

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseUsageJSONAndStreams(t *testing.T) {
	cases := []struct {
		name, ct, body string
		in, out        int64
		cost           float64 // -1 = no cost
		model          string
	}{
		{"openrouter json", "application/json",
			`{"model":"qwen/qwen3-32b","usage":{"input_tokens":10,"output_tokens":5,"cost":0.00123,"cost_details":{"upstream_inference_cost":null}}}`,
			10, 5, 0.00123, "qwen/qwen3-32b"},
		{"openrouter json null cost", "application/json",
			`{"model":"m","usage":{"input_tokens":10,"output_tokens":5,"cost":null}}`, 10, 5, -1, "m"},
		{"openai json", "application/json; charset=utf-8",
			`{"model":"gpt-4","usage":{"prompt_tokens":7,"completion_tokens":3}}`, 7, 3, -1, "gpt-4"},
		{"anthropic sse", "text/event-stream",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"anthropic/claude-haiku-4.5\",\"usage\":{\"input_tokens\":25,\"output_tokens\":1}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":40,\"cost\":0.0002}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			25, 40, 0.0002, "anthropic/claude-haiku-4.5"},
		{"openai sse", "text/event-stream",
			"data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"cost\":0.5}}\n\n" +
				"data: [DONE]\n\n",
			8, 2, 0.5, "gpt-4o"},
	}
	for _, c := range cases {
		u, ok := parseUsage([]byte(c.body), c.ct)
		if !ok {
			t.Errorf("%s: not parsed", c.name)
			continue
		}
		if u.InputTokens != c.in || u.OutputTokens != c.out || u.Model != c.model {
			t.Errorf("%s: got %d/%d %q, want %d/%d %q", c.name, u.InputTokens, u.OutputTokens, u.Model, c.in, c.out, c.model)
		}
		switch {
		case c.cost < 0 && u.CostUSD != nil:
			t.Errorf("%s: cost = %v, want none", c.name, *u.CostUSD)
		case c.cost >= 0 && (u.CostUSD == nil || *u.CostUSD != c.cost):
			t.Errorf("%s: cost = %v, want %v", c.name, u.CostUSD, c.cost)
		}
	}
}

func TestOpenRouterBilledByReportedCost(t *testing.T) {
	st := NewSpendingTracker(nil)

	// $0.00123 = 0.123 cents = 123 milli-cents
	st.trackSpending("c1", OpenRouterHost, []byte(`{"model":"anthropic/claude-haiku-4.5","usage":{"input_tokens":1000000,"output_tokens":1000000,"cost":0.00123}}`))
	if got := st.GetSpending("c1"); got != 123 {
		t.Errorf("spending = %d milli-cents, want 123 (cost × 100000, not the token table)", got)
	}

	// Null cost: conservative estimate ($15 / $75 per million tokens).
	st.trackSpending("c2", OpenRouterHost, []byte(`{"model":"x/y","usage":{"input_tokens":1000,"output_tokens":1000,"cost":null}}`))
	want := (1000*openRouterFallbackPricing.InputPerToken + 1000*openRouterFallbackPricing.OutputPerToken) / 1000
	if got := st.GetSpending("c2"); got != want {
		t.Errorf("null cost: spending = %d, want %d (fallback estimate)", got, want)
	}

	// Anthropic ignores a cost field and keeps using the price table.
	st.trackSpending("c3", "api.anthropic.com", []byte(`{"model":"claude-haiku-4-5","usage":{"input_tokens":1000,"output_tokens":0,"cost":99}}`))
	if got := st.GetSpending("c3"); got != 80 {
		t.Errorf("anthropic spending = %d, want 80 from the price table", got)
	}
}

// openRouterTLSMock serves a TLS mock and returns a transport that sends
// openrouter.ai:443 to it.
func openRouterTLSMock(t *testing.T, h http.HandlerFunc) (*httptest.Server, *http.Transport) {
	t.Helper()
	mock := httptest.NewTLSServer(h)
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, OpenRouterHost+":") {
				addr = mock.Listener.Addr().String()
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		},
	}
	return mock, tr
}

func TestOpenRouterRelayInjectsKeyAndBills(t *testing.T) {
	var gotAuth, gotXKey, gotEnc, gotPath string
	mock, tr := openRouterTLSMock(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotXKey, gotEnc, gotPath = r.Header.Get("Authorization"), r.Header.Get("x-api-key"), r.Header.Get("Accept-Encoding"), r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		payload := `{"type":"message","model":"qwen/qwen3-32b","usage":{"input_tokens":12,"output_tokens":3,"cost":0.0005}}`
		if strings.Contains(gotEnc, "gzip") {
			// Compressed responses must still be billed.
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			io.WriteString(zw, payload)
			zw.Close()
			return
		}
		io.WriteString(w, payload)
	})
	defer mock.Close()

	st := NewSpendingTracker(nil)
	st.transport = tr
	st.SetAPIKey(OpenRouterHost, "sk-or-test")
	st.EnableHost(OpenRouterHost, true)
	addr, _ := st.RegisterContainer("c1", 0, 0)

	req, _ := http.NewRequest(http.MethodPost, "http://openrouter.ai/api/v1/messages", strings.NewReader(`{"model":"qwen/qwen3-32b","max_tokens":5,"messages":[]}`))
	req.Header.Set("x-api-key", "container-supplied")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := proxyClient(addr).Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if gotPath != "/api/v1/messages" || gotAuth != "Bearer sk-or-test" || gotXKey != "" {
		t.Errorf("upstream saw path %q auth %q x-api-key %q", gotPath, gotAuth, gotXKey)
	}
	if !strings.Contains(string(body), `"cost":0.0005`) {
		t.Errorf("client got %q, want the decoded JSON", body)
	}
	if got := st.GetSpending("c1"); got != 50 {
		t.Errorf("spending = %d milli-cents, want 50 ($0.0005)", got)
	}
	acts := st.GetActivity("c1")
	if len(acts) != 1 || acts[0].Host != OpenRouterHost || acts[0].CostMicro != 50000 || acts[0].Model != "qwen/qwen3-32b" {
		t.Errorf("activity = %+v", acts)
	}
}

func TestOpenRouterStreamingPassedThroughAndBilled(t *testing.T) {
	mock, tr := openRouterTLSMock(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
		f.Flush()
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9,\"cost\":0.001}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	defer mock.Close()

	st := NewSpendingTracker(nil)
	st.transport = tr
	st.SetAPIKey(OpenRouterHost, "sk-or-test")
	st.EnableHost(OpenRouterHost, true)
	addr, _ := st.RegisterContainer("c1", 0, 0)

	resp, err := proxyClient(addr).Post("http://openrouter.ai/api/v1/messages", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "message_stop") || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Errorf("stream not passed through: %q", body)
	}
	if got := st.GetSpending("c1"); got != 100 {
		t.Errorf("spending = %d milli-cents, want 100 ($0.001)", got)
	}
}

func TestOpenRouterBudgetEnforced(t *testing.T) {
	calls := 0
	mock, tr := openRouterTLSMock(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"usage":{"input_tokens":1,"output_tokens":1,"cost":0.01}}`)
	})
	defer mock.Close()

	st := NewSpendingTracker(nil)
	st.transport = tr
	st.SetAPIKey(OpenRouterHost, "sk-or-test")
	st.EnableHost(OpenRouterHost, true)
	addr, _ := st.RegisterContainer("c1", 1000, 1000) // budget 1000 milli-cents, already spent
	resp, err := proxyClient(addr).Post("http://openrouter.ai/api/v1/messages", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || calls != 0 {
		t.Errorf("status %d, upstream calls %d; want 429 and no upstream call", resp.StatusCode, calls)
	}
}
