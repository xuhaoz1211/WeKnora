package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

type httpFactsContextKey struct{}

// WithHTTPFacts attaches numeric request units to an outbound request. The
// original JSON body is never stored in this context value.
func WithHTTPFacts(ctx context.Context, facts types.JSONMap) context.Context {
	return context.WithValue(ctx, httpFactsContextKey{}, cloneMetrics(facts))
}

func HTTPFactsFromContext(ctx context.Context) types.JSONMap {
	facts, _ := ctx.Value(httpFactsContextKey{}).(types.JSONMap)
	return cloneMetrics(facts)
}

// RequestFacts extracts counts from a protocol body without retaining any of
// its text, image bytes, audio bytes, or nested objects.
func RequestFacts(body any) types.JSONMap {
	facts := types.JSONMap{}
	root := indirectValue(reflect.ValueOf(body))
	if !root.IsValid() || root.Kind() != reflect.Map || root.Type().Key().Kind() != reflect.String {
		return facts
	}
	for _, key := range []string{"input", "documents", "passages", "texts", "messages"} {
		value := root.MapIndex(reflect.ValueOf(key).Convert(root.Type().Key()))
		if !value.IsValid() {
			continue
		}
		value = indirectValue(value)
		if value.IsValid() && (value.Kind() == reflect.Slice || value.Kind() == reflect.Array) {
			facts[requestUnitName(key)] = float64(value.Len())
		}
	}
	if value := root.MapIndex(reflect.ValueOf("query").Convert(root.Type().Key())); value.IsValid() {
		facts["queries"] = float64(1)
	}
	images, audio := countMediaParts(reflect.ValueOf(body), 0)
	if images > 0 {
		facts["images"] = float64(images)
	}
	if audio > 0 {
		facts["audio_files"] = float64(audio)
	}
	return facts
}

func indirectValue(value reflect.Value) reflect.Value {
	for value.IsValid() && (value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer) {
		if value.IsNil() {
			return reflect.Value{}
		}
		value = value.Elem()
	}
	return value
}

// Protocol encoders accept concrete slices and message structs as well as
// map[string]any. Walk those shapes directly instead of re-marshaling bodies
// that may contain large base64 images. Only counts and JSON field names are
// inspected; media bytes and prompt text are never copied into event facts.
func countMediaParts(value reflect.Value, depth int) (images, audio int) {
	if depth > 64 {
		return 0, 0
	}
	value = indirectValue(value)
	if !value.IsValid() {
		return 0, 0
	}
	switch value.Kind() {
	case reflect.Map:
		if value.Type().Key().Kind() != reflect.String {
			return 0, 0
		}
		iterator := value.MapRange()
		for iterator.Next() {
			key := iterator.Key().String()
			child := indirectValue(iterator.Value())
			if !child.IsValid() {
				continue
			}
			switch key {
			case "image_url", "input_image", "inline_data", "inlineData":
				images++
			case "input_audio":
				audio++
			}
			imagesChild, audioChild := countMediaParts(child, depth+1)
			images += imagesChild
			audio += audioChild
		}
	case reflect.Struct:
		typeOfValue := value.Type()
		for index := 0; index < value.NumField(); index++ {
			fieldInfo := typeOfValue.Field(index)
			if fieldInfo.PkgPath != "" { // unexported
				continue
			}
			name := strings.Split(fieldInfo.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = fieldInfo.Name
			}
			child := indirectValue(value.Field(index))
			if !child.IsValid() {
				continue
			}
			switch name {
			case "image_url", "input_image", "inline_data", "inlineData":
				images++
			case "input_audio":
				audio++
			}
			imagesChild, audioChild := countMediaParts(child, depth+1)
			images += imagesChild
			audio += audioChild
		}
	case reflect.Slice:
		if value.Type().Elem().Kind() == reflect.Uint8 {
			return images, audio
		}
		fallthrough
	case reflect.Array:
		for index := 0; index < value.Len(); index++ {
			imagesChild, audioChild := countMediaParts(value.Index(index), depth+1)
			images += imagesChild
			audio += audioChild
		}
	}
	return images, audio
}

func requestUnitName(key string) string {
	switch key {
	case "input":
		return "input_items"
	case "documents":
		return "documents"
	case "passages":
		return "documents"
	case "texts":
		return "documents"
	case "messages":
		return "messages"
	default:
		return key
	}
}

// HTTPRequest builds the metering descriptor from Endpoint's non-secret model
// identity and the numeric facts attached by NewRequest/newPost.
func HTTPRequest(ctx context.Context, modelID, modelName, path, contentType string) Request {
	facts := HTTPFactsFromContext(ctx)
	path = strings.ToLower(path)
	service := "other"
	switch {
	case strings.Contains(path, "embedding"):
		service = "embedding"
	case strings.Contains(path, "rerank"):
		service = "rerank"
	case strings.Contains(path, "transcription") || strings.HasPrefix(contentType, "multipart/") || metricNumber(facts, "audio_files") > 0:
		service = "asr"
	case strings.Contains(path, "chat") || strings.Contains(path, "messages") || strings.Contains(path, "responses") || strings.Contains(path, "generatecontent"):
		if metricNumber(facts, "images") > 0 {
			service = "vlm"
		} else {
			service = "chat"
		}
	}
	return Request{ModelID: modelID, ModelName: modelName, Service: service, Metrics: facts}
}

// ExtractResponse normalizes provider-reported usage across the protocols used
// by WeKnora. It takes the maximum of each counter across stream snapshots,
// never sums deltas. The boolean in UsageReported is derived later from the
// normalized counts; a usage:{} object alone does not invent consumption.
func ExtractResponse(raw []byte, service string) (*types.TokenUsage, types.JSONMap) {
	metrics := types.JSONMap{}
	if len(raw) == 0 {
		return nil, metrics
	}
	var usageMaps []map[string]any
	var roots []any
	var root any
	if json.Unmarshal(raw, &root) == nil {
		roots = append(roots, root)
	} else {
		for _, line := range bytes.Split(raw, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			var event any
			if json.Unmarshal(line, &event) == nil {
				roots = append(roots, event)
			}
		}
	}
	for _, item := range roots {
		collectUsageMaps(item, &usageMaps)
		collectDuration(item, metrics)
	}
	// A large embedding response may have left only a suffix in tail. Decode
	// the usage object directly after its key rather than trying to parse the
	// truncated outer JSON (and instead of retaining all vectors).
	usageMaps = append(usageMaps, decodeUsageFragments(raw)...)
	if len(usageMaps) == 0 {
		return nil, metrics
	}
	usage := &types.TokenUsage{}
	found := false
	for _, item := range usageMaps {
		prompt := firstNumber(item, "prompt_tokens", "input_tokens", "promptTokenCount", "InputTokens")
		completion := firstNumber(item, "completion_tokens", "output_tokens", "candidatesTokenCount", "OutputTokens")
		total := firstNumber(item, "total_tokens", "totalTokenCount", "TotalTokens")
		if completion == 0 && total > prompt && service != "embedding" && service != "rerank" &&
			service != "ollama_embedding" && service != "asr" {
			completion = total - prompt
		}
		cacheRead := firstNumber(item, "cache_read_tokens", "cache_read_input_tokens", "cachedContentTokenCount", "prompt_cache_hit_tokens")
		cacheWrite := firstNumber(item, "cache_write_tokens", "cache_creation_input_tokens")
		cacheMiss := firstNumber(item, "cache_miss_tokens", "prompt_cache_miss_tokens")
		cacheReported := hasNumber(item, "cache_read_tokens", "cache_read_input_tokens", "cachedContentTokenCount",
			"prompt_cache_hit_tokens", "cache_write_tokens", "cache_creation_input_tokens", "cache_miss_tokens",
			"prompt_cache_miss_tokens")
		for _, detailsKey := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if details, ok := item[detailsKey].(map[string]any); ok {
				cacheRead = math.Max(cacheRead, firstNumber(details, "cached_tokens"))
				cacheWrite = math.Max(cacheWrite, firstNumber(details, "cache_write_tokens"))
				cacheReported = cacheReported || hasNumber(details, "cached_tokens", "cache_write_tokens")
			}
		}
		if cached := firstNumber(item, "cached_tokens"); cached > cacheRead {
			cacheRead = cached
		}
		cacheReported = cacheReported || hasNumber(item, "cached_tokens")
		usage.PromptTokens = maxInt(usage.PromptTokens, nonnegativeInt(prompt))
		usage.CompletionTokens = maxInt(usage.CompletionTokens, nonnegativeInt(completion))
		usage.TotalTokens = maxInt(usage.TotalTokens, nonnegativeInt(total))
		usage.CacheReadTokens = maxInt(usage.CacheReadTokens, nonnegativeInt(cacheRead))
		usage.CacheWriteTokens = maxInt(usage.CacheWriteTokens, nonnegativeInt(cacheWrite))
		usage.CacheMissTokens = maxInt(usage.CacheMissTokens, nonnegativeInt(cacheMiss))
		usage.CacheReported = usage.CacheReported || cacheReported
		found = true
		if seconds := firstNumber(item, "seconds"); seconds > 0 {
			metrics["duration_seconds"] = math.Max(metricNumber(metrics, "duration_seconds"), seconds)
		}
	}
	if !found {
		return nil, metrics
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 &&
		(service == "embedding" || service == "rerank" || service == "ollama_embedding") {
		usage.PromptTokens = usage.TotalTokens
	}
	usage.CachedTokens = usage.CacheReadTokens
	if usage.CacheReported {
		usage.CacheStatus = types.PromptCacheStatusMiss
		if usage.CacheReadTokens > 0 {
			usage.CacheStatus = types.PromptCacheStatusHit
		}
	} else {
		usage.CacheStatus = types.PromptCacheStatusUnreported
	}
	return usage, metrics
}

func collectUsageMaps(value any, output *[]map[string]any) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if key == "usage" || key == "usageMetadata" || key == "Usage" {
				if usage, ok := child.(map[string]any); ok {
					*output = append(*output, usage)
				}
			}
			if key == "token_usage" {
				switch child.(type) {
				case float64, float32, int, int64, json.Number:
					total := firstNumber(map[string]any{"value": child}, "value")
					*output = append(*output, map[string]any{"total_tokens": total})
				}
			}
			collectUsageMaps(child, output)
		}
	case []any:
		for _, child := range node {
			collectUsageMaps(child, output)
		}
	}
}

func collectDuration(value any, metrics types.JSONMap) {
	switch node := value.(type) {
	case map[string]any:
		if duration := firstNumber(node, "duration"); duration > 0 {
			metrics["duration_seconds"] = math.Max(metricNumber(metrics, "duration_seconds"), duration)
		}
		for _, child := range node {
			collectDuration(child, metrics)
		}
	case []any:
		for _, child := range node {
			collectDuration(child, metrics)
		}
	}
}

func decodeUsageFragments(raw []byte) []map[string]any {
	var output []map[string]any
	for _, key := range [][]byte{[]byte(`"usage"`), []byte(`"usageMetadata"`), []byte(`"Usage"`)} {
		offset := 0
		for offset < len(raw) {
			index := bytes.Index(raw[offset:], key)
			if index < 0 {
				break
			}
			position := offset + index + len(key)
			for position < len(raw) && (raw[position] == ' ' || raw[position] == '\r' || raw[position] == '\n' || raw[position] == '\t' || raw[position] == ':') {
				position++
			}
			if position < len(raw) && raw[position] == '{' {
				decoder := json.NewDecoder(bytes.NewReader(raw[position:]))
				decoder.UseNumber()
				var item map[string]any
				if decoder.Decode(&item) == nil {
					output = append(output, item)
				}
			}
			offset += index + len(key)
		}
	}
	return output
}

func firstNumber(values map[string]any, keys ...string) float64 {
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			continue
		}
		switch number := value.(type) {
		case json.Number:
			parsed, _ := number.Float64()
			return parsed
		case float64:
			return number
		case float32:
			return float64(number)
		case int:
			return float64(number)
		case int64:
			return float64(number)
		}
	}
	return 0
}

func hasNumber(values map[string]any, keys ...string) bool {
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			continue
		}
		switch number := value.(type) {
		case json.Number:
			if _, err := number.Float64(); err == nil {
				return true
			}
		case float64, float32, int, int64:
			return true
		}
	}
	return false
}

func nonnegativeInt(value float64) int {
	if value <= 0 {
		return 0
	}
	if value >= float64(math.MaxInt) {
		return math.MaxInt
	}
	return int(value)
}

func maxInt(a, b int) int {
	if b > a {
		return b
	}
	return a
}
