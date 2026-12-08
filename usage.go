package tokengraph

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var counterKeys = map[string]string{
	"input":     "gen_ai.usage.input_tokens",
	"output":    "gen_ai.usage.output_tokens",
	"read":      "gen_ai.usage.cache_read.input_tokens",
	"write":     "gen_ai.usage.cache_write.input_tokens",
	"short":     "tokengraph.usage.cache_write_5m_tokens",
	"long":      "tokengraph.usage.cache_write_1h_tokens",
	"reasoning": "gen_ai.usage.reasoning.output_tokens",
}
var decimal = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})$`)
var invalidUsage = errors.New("invalid_usage")

type counts map[string]int64

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func counter(v any) (int64, bool, error) {
	var n int64
	switch value := v.(type) {
	case nil:
		return 0, false, nil
	case int:
		n = int64(value)
	case int32:
		n = int64(value)
	case int64:
		n = value
	case float64:
		if value < 0 || value > 1<<53-1 || math.Trunc(value) != value {
			return 0, false, invalidUsage
		}
		n = int64(value)
	case json.Number:
		return counter(string(value))
	case string:
		if !decimal.MatchString(value) {
			return 0, false, invalidUsage
		}
		var err error
		n, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, false, invalidUsage
		}
	default:
		return 0, false, invalidUsage
	}
	if n < 0 {
		return 0, false, invalidUsage
	}
	return n, true, nil
}

func readCounts(values map[string]any) (counts, error) {
	out := counts{}
	for name, val := range values {
		n, exists, err := counter(val)
		if err != nil {
			return nil, err
		}
		if exists {
			out[name] = n
		}
	}
	return out, nil
}

func google(usage map[string]any) (counts, bool, error) {
	field := func(camel, snake string) any {
		if usage[camel] != nil {
			return usage[camel]
		}
		return usage[snake]
	}
	counts := counts{}
	for _, f := range []struct{ name, camel, snake string }{
		{"total", "totalTokenCount", "total_token_count"},
		{"input", "promptTokenCount", "prompt_token_count"},
		{"output", "candidatesTokenCount", "candidates_token_count"},
		{"read", "cachedContentTokenCount", "cached_content_token_count"},
		{"reasoning", "thoughtsTokenCount", "thoughts_token_count"},
		{"tools", "toolUsePromptTokenCount", "tool_use_prompt_token_count"},
	} {
		v, present := usage[f.camel]
		if !present {
			v, present = usage[f.snake]
		}
		if !present {
			continue
		}
		n, valid, err := counter(v)
		if err != nil || !valid {
			return nil, false, invalidUsage
		}
		counts[f.name] = n
	}
	total, present := counts["total"]
	if !present {
		return nil, false, nil
	}
	for _, n := range counts {
		if n > math.MaxInt32 {
			return nil, false, invalidUsage
		}
	}
	if counts["read"] > counts["input"] || counts["input"]+counts["output"]+counts["reasoning"]+counts["tools"] != total {
		return nil, false, invalidUsage
	}
	unsupported := counts["tools"] != 0
	for _, value := range []any{
		field("promptTokensDetails", "prompt_tokens_details"),
		field("cacheTokensDetails", "cache_tokens_details"),
		field("candidatesTokensDetails", "candidates_tokens_details"),
	} {
		if value == nil {
			continue
		}
		arr, ok := value.([]any)
		unsupported = unsupported || !ok
		for _, row := range arr {
			unsupported = unsupported || object(row)["modality"] != "TEXT"
		}
	}
	return map[string]int64{
		"input": counts["input"], "output": counts["output"] + counts["reasoning"],
		"read": counts["read"], "reasoning": counts["reasoning"], "write": 0, "short": 0, "long": 0,
	}, unsupported, nil
}

func excludedCache(u map[string]any, bedrock bool) (counts, error) {
	values := map[string]any{
		"input": u["input_tokens"], "output": u["output_tokens"],
		"read": u["cache_read_input_tokens"], "write": u["cache_creation_input_tokens"],
	}
	if bedrock {
		values = map[string]any{
			"input": u["inputTokens"], "output": u["outputTokens"],
			"read": u["cacheReadInputTokens"], "write": u["cacheWriteInputTokens"],
		}
	}
	initial, err := readCounts(values)
	if err != nil {
		return nil, err
	}
	write, has := initial["write"]
	if has && write == 0 {
		initial["short"], initial["long"] = 0, 0
		return initial, nil
	}
	if !bedrock {
		detail := object(u["cache_creation"])
		values["short"], values["long"] = detail["ephemeral_5m_input_tokens"], detail["ephemeral_1h_input_tokens"]
		return readCounts(values)
	}
	rows, _ := u["cacheDetails"].([]any)
	if !has || len(rows) == 0 || len(rows) > 2 {
		return initial, nil
	}
	details := counts{}
	for _, row := range rows {
		m := object(row)
		ttl, _ := m["ttl"].(string)
		n, found, err := counter(m["inputTokens"])
		_, duplicate := details[ttl]
		if (ttl != "5m" && ttl != "1h") || err != nil || !found || duplicate {
			return initial, nil
		}
		details[ttl] = n
	}
	if details["5m"]+details["1h"] == write {
		initial["short"], initial["long"] = details["5m"], details["1h"]
	}
	return initial, nil
}

func openAI(u map[string]any, responses, proxy bool) (counts, bool, error) {
	in, out := u["prompt_tokens"], u["completion_tokens"]
	inDetails, outDetails := object(u["prompt_tokens_details"]), object(u["completion_tokens_details"])
	if responses {
		in, out = u["input_tokens"], u["output_tokens"]
		inDetails, outDetails = object(u["input_tokens_details"]), object(u["output_tokens_details"])
	}
	values, err := readCounts(map[string]any{
		"input": in, "output": out, "read": inDetails["cached_tokens"], "reasoning": outDetails["reasoning_tokens"],
	})
	if err != nil {
		return nil, false, err
	}
	if !proxy {
		values["write"], values["short"], values["long"] = 0, 0, 0
	}
	unsupported := false
	for _, details := range []map[string]any{inDetails, outDetails} {
		for key, value := range details {
			if value != nil && (strings.Contains(key, "audio") || strings.Contains(key, "image") || strings.Contains(key, "video")) {
				n, _, err := counter(value)
				unsupported = unsupported || err != nil || n != 0
			}
		}
	}
	return values, unsupported, nil
}

func usageAttributes(route string, usage map[string]any, responses bool) map[string]any {
	if len(usage) == 0 {
		return nil
	}
	var values counts
	var unsupported bool
	var err error
	excluded := route == "anthropic" || route == "bedrock"
	switch {
	case excluded:
		values, err = excludedCache(usage, route == "bedrock")
	case route == "gemini_developer" || route == "vertex":
		values, unsupported, err = google(usage)
	default:
		values, unsupported, err = openAI(usage, responses, route == "litellm")
	}
	if err != nil || len(values) == 0 {
		return nil
	}

	in, hasInput := values["input"]
	out, hasOutput := values["output"]
	read, hasRead := values["read"]
	write, hasWrite := values["write"]
	short, hasShort := values["short"]
	long, hasLong := values["long"]
	if (!excluded && hasInput && hasRead && read > in) ||
		(hasOutput && values["reasoning"] > out) ||
		(hasWrite && hasShort && hasLong && short+long != write) {
		return nil
	}

	attrs := map[string]any{"tokengraph.usage.modality": "text"}
	if unsupported {
		attrs["tokengraph.usage.modality"] = "unsupported"
	}
	for field, key := range counterKeys {
		if value, ok := values[field]; ok {
			attrs[key] = value
		}
	}
	if hasInput {
		if !excluded {
			attrs["tokengraph.usage.context_tokens"] = in
		} else if hasRead && hasWrite && read <= math.MaxInt64-in && write <= math.MaxInt64-in-read {
			attrs["tokengraph.usage.context_tokens"] = in + read + write
		}
	}
	return attrs
}
