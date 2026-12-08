package tokengraph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func attrs(t *testing.T, trace Trace) map[string]string {
	t.Helper()
	body, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "PRIVATE_SENTINEL") {
		t.Fatal("native private field escaped")
	}
	var typed struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Attributes []struct {
						Key   string
						Value map[string]string
					}
				}
			}
		}
	}
	if err := json.Unmarshal(body, &typed); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, attr := range typed.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes {
		for _, value := range attr.Value {
			out[attr.Key] = value
		}
	}
	return out
}

func TestNativeUsage(t *testing.T) {
	input, err := os.ReadFile("testdata/native-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name       string
		Context    Context
		Completion Completion
		Expected   map[string]string
		Absent     []string
	}
	if err := json.Unmarshal(input, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			trace, err := BuildTrace(c.Context, c.Completion, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			got := attrs(t, trace)
			for key, expected := range c.Expected {
				if got[key] != expected {
					t.Errorf("%s = %q, want %q", key, got[key], expected)
				}
			}
			for _, key := range c.Absent {
				if _, exists := got[key]; exists {
					t.Errorf("unexpected counter %s", key)
				}
			}
		})
	}
}

func TestObservePreservesResult(t *testing.T) {
	tel := Context{Route: "openai", Model: "fixture", Service: "example"}
	calls, exports := 0, 0
	invoke := func() (string, error) { calls++; return "PRIVATE_SENTINEL", nil }
	selectMetadata := func(string) Completion { return Completion{} }
	sdk := SDK{Emit: func(context.Context, Trace) error { exports++; return errors.New("synthetic_down") }}
	result, err := Observe(context.Background(), sdk, tel, invoke, selectMetadata)
	if result != "PRIVATE_SENTINEL" || err != nil || calls != 1 || exports != 0 {
		t.Fatal("disabled SDK instrumented the call")
	}
	sdk.Enabled = true
	result, err = Observe(context.Background(), sdk, tel, invoke, selectMetadata)
	if result != "PRIVATE_SENTINEL" || err != nil || calls != 2 || exports != 1 {
		t.Fatal("export error replaced the application result")
	}
}

func TestExporterDoesNotFollowRedirects(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "" {
			t.Error("loopback exporter forwarded credentials")
		}
		http.Redirect(w, r, "/alternative", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	if _, err := HTTPExporter(server.URL+"/v1/traces", strings.Repeat("a", 64)); err == nil {
		t.Fatal("accepted a bearer token over cleartext")
	}
	emit, err := HTTPExporter(server.URL+"/v1/traces", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := emit(context.Background(), Trace{}); err == nil || requests != 1 {
		t.Fatalf("redirect should fail after one POST; requests = %d, err = %v", requests, err)
	}
}

func TestWarnBeforeLimitDoesNotHoldInvocation(t *testing.T) {
	started := make(chan SpendWarning, 2)
	release := make(chan struct{})
	defer close(release)
	invoke := func() (string, error) { return "original", nil }
	c := Context{ProjectedSpendMicros: 80}
	s := SDK{WarnBeforeLimit: &WarnBeforeLimit{
		Enabled: true, LimitMicros: 100, OnWarning: func(w SpendWarning) {
			started <- w
			<-release
			panic("callback error")
		},
	}}
	if got, err := Observe(context.Background(), s, c, invoke, nil); got != "original" || err != nil {
		t.Fatalf("original result missing: %v", err)
	}
	select {
	case warning := <-started:
		if warning != (SpendWarning{Currency: "USD", ProjectedSpendMicros: 80, LimitMicros: 100}) {
			t.Fatalf("unexpected warning %#v", warning)
		}
	case <-time.After(time.Second):
		t.Fatal("warning was not dispatched")
	}
	for i := 0; i < 10; i++ {
		if got, err := Observe(context.Background(), s, c, invoke, nil); got != "original" || err != nil {
			t.Fatalf("original result missing: %v", err)
		}
	}
	select {
	case <-started:
		t.Fatal("warning queued while callback was already active")
	default:
	}
}
