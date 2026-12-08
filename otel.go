// Package tokengraph emits opt-in metadata-only GenAI spans over standard OTLP/HTTP.
package tokengraph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type Context struct {
	Route, Model, Service, Workflow, API, Region, Routing, Tier string
	ProviderEndpoint, Deployment, TraceID, ParentSpanID         string
	// ProjectedSpendMicros is application-projected cumulative USD in integer millionths.
	ProjectedSpendMicros int64
}

type Completion struct {
	Usage             map[string]any
	Model, ResponseID string
}

type Trace map[string]any

var profiles = map[string][3]string{
	"openai":           {"openai", "chat", "openai_chat_v1"},
	"anthropic":        {"anthropic", "messages.create", "anthropic_messages_v1"},
	"gemini_developer": {"gcp.gemini", "generate_content", "gemini_generate_content_v1"},
	"vertex":           {"gcp.vertex_ai", "generate_content", "gemini_generate_content_v1"},
	"bedrock":          {"aws.bedrock", "converse", ""},
	"azure_openai":     {"azure.ai.openai", "chat", "openai_chat_v1"},
	"litellm":          {"litellm", "chat", ""},
}

var labelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,127}$`)
var hexPattern = regexp.MustCompile(`^[a-f0-9]+$`)
var tokenPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func label(value string) string {
	if labelPattern.MatchString(value) {
		return value
	}
	return ""
}

func safeID(value string, size int) string {
	if len(value) == size && hexPattern.MatchString(value) && strings.Trim(value, "0") != "" {
		return value
	}
	return ""
}

func newID(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func origin(value string) string {
	if len(value) > 2048 {
		return ""
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return "https://" + u.Host
}

func attributes(in map[string]any) []map[string]any {
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(in))
	for _, key := range keys {
		var value map[string]string
		switch v := in[key].(type) {
		case string:
			if v == "" {
				continue
			}
			value = map[string]string{"stringValue": v}
		case int64:
			value = map[string]string{"intValue": strconv.FormatInt(v, 10)}
		default:
			continue
		}
		out = append(out, map[string]any{"key": key, "value": value})
	}
	return out
}

// BuildTrace builds one metadata-only GenAI CLIENT span. A zero start uses the current time.
func BuildTrace(c Context, completion Completion, start time.Time) (Trace, error) {
	profile, exists := profiles[c.Route]
	model, service := label(c.Model), label(c.Service)
	if !exists || model == "" || service == "" {
		return nil, errors.New("invalid_trace_context")
	}
	end := time.Now()
	if start.IsZero() {
		start = end
	}
	if start.UnixNano() < 0 || start.After(end) {
		return nil, errors.New("invalid_trace_time")
	}
	provider, operation, contract := profile[0], profile[1], profile[2]
	responses := c.API == "responses" && (c.Route == "openai" || c.Route == "azure_openai")
	if responses {
		operation, contract = "responses.create", "openai_responses_v1"
	}

	version, basis := "2", "input_includes_cache"
	if c.Route == "bedrock" {
		version = "1"
	}
	if c.Route == "bedrock" || c.Route == "anthropic" {
		basis = "input_excludes_cache"
	}
	attrs := map[string]any{
		"gen_ai.provider.name": provider, "gen_ai.request.model": model,
		"gen_ai.response.model": label(completion.Model), "gen_ai.operation.name": operation,
		"tokengraph.route": c.Route, "tokengraph.usage.contract": contract,
		"tokengraph.usage.version": version, "tokengraph.usage.basis": basis,
		"tokengraph.usage.output_basis": "includes_reasoning",
		"tokengraph.cloud.region":       label(c.Region), "tokengraph.pricing.route": label(c.Routing),
		"tokengraph.pricing.option": label(c.Tier), "tokengraph.endpoint": origin(c.ProviderEndpoint),
		"tokengraph.deployment.id": label(c.Deployment), "gen_ai.response.id": label(completion.ResponseID),
		"workflow": label(c.Workflow),
	}
	for key, value := range usageAttributes(c.Route, completion.Usage, responses) {
		attrs[key] = value
	}

	traceID, parentID := safeID(c.TraceID, 32), ""
	if traceID != "" {
		parentID = safeID(c.ParentSpanID, 16)
	} else {
		var err error
		if traceID, err = newID(16); err != nil {
			return nil, err
		}
	}
	spanID, err := newID(8)
	if err != nil {
		return nil, err
	}
	span := map[string]any{
		"traceId": traceID, "spanId": spanID, "name": "model request", "kind": 3,
		"startTimeUnixNano": strconv.FormatInt(start.UnixNano(), 10),
		"endTimeUnixNano":   strconv.FormatInt(end.UnixNano(), 10),
		"attributes":        attributes(attrs),
	}
	if parentID != "" {
		span["parentSpanId"] = parentID
	}
	return Trace{"resourceSpans": []any{map[string]any{
		"resource": map[string]any{"attributes": attributes(map[string]any{"service.name": service})},
		"scopeSpans": []any{map[string]any{
			"scope": map[string]string{"name": "tokengraph.sdk"},
			"spans": []any{span},
		}},
	}}}, nil
}

type Emit func(context.Context, Trace) error

// HTTPExporter makes one bounded OTLP/HTTP POST. Redirects and retries are off.
func HTTPExporter(endpoint, token string) (Emit, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("invalid_otlp_destination")
	}
	host := u.Hostname()
	local := u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
	if (u.Scheme != "https" && !local) || host == "" || (local && token != "") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!strings.HasSuffix(u.EscapedPath(), "/v1/traces") || (token != "" && !tokenPattern.MatchString(token)) {
		return nil, errors.New("invalid_otlp_destination")
	}
	client := &http.Client{
		Timeout:       1500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, trace Trace) error {
		body, err := json.Marshal(trace)
		if err != nil {
			return errors.New("otel_export_failed")
		}
		req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
		if err != nil {
			return errors.New("otel_export_failed")
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return errors.New("otel_export_failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return errors.New("otel_export_failed")
		}
		return nil
	}, nil
}

type SpendWarning struct {
	Currency             string
	ProjectedSpendMicros int64
	LimitMicros          int64
}

// WarnBeforeLimit options are local and immutable after attaching them to an SDK.
type WarnBeforeLimit struct {
	Enabled     bool
	LimitMicros int64
	OnWarning   func(SpendWarning)
	pending     atomic.Bool
}

func (w *WarnBeforeLimit) warn(projected int64) {
	if w == nil || !w.Enabled || w.LimitMicros <= 0 || w.LimitMicros > (1<<53)-1 ||
		projected > (1<<53)-1 || projected < w.LimitMicros-w.LimitMicros/5 ||
		!w.pending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer w.pending.Store(false)
		defer func() { _ = recover() }()
		if w.OnWarning != nil {
			w.OnWarning(SpendWarning{Currency: "USD", ProjectedSpendMicros: projected, LimitMicros: w.LimitMicros})
		} else {
			log.Print("TokenGraph: projected spend is approaching the configured USD limit.")
		}
	}()
}

type SDK struct {
	Enabled         bool
	Emit            Emit
	WarnBeforeLimit *WarnBeforeLimit
}

func (s SDK) Record(ctx context.Context, c Context, completion Completion, start time.Time) (ok bool) {
	if !s.Enabled || s.Emit == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	trace, err := BuildTrace(c, completion, start)
	return err == nil && s.Emit(ctx, trace) == nil
}

// Observe runs the customer's call once. A telemetry error never replaces its result.
func Observe[T any](ctx context.Context, s SDK, c Context, invoke func() (T, error), selectMetadata func(T) Completion) (T, error) {
	s.WarnBeforeLimit.warn(c.ProjectedSpendMicros)
	start := time.Now()
	result, err := invoke()
	if err == nil && s.Enabled && s.Emit != nil && selectMetadata != nil {
		func() {
			defer func() { _ = recover() }()
			s.Record(ctx, c, selectMetadata(result), start)
		}()
	}
	return result, err
}
