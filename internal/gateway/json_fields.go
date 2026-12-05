package gateway

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
)

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func stringField(obj map[string]any, name string) (string, bool) {
	value, ok := field(obj, name)
	if !ok {
		return "", false
	}
	s, ok := value.(string)
	return s, ok && s != ""
}

func mapField(obj map[string]any, name string) (map[string]any, bool) {
	value, ok := field(obj, name)
	if !ok {
		return nil, false
	}
	m, ok := value.(map[string]any)
	return m, ok
}

func boolField(obj map[string]any, name string) (bool, bool) {
	value, ok := field(obj, name)
	if !ok {
		return false, false
	}
	b, ok := value.(bool)
	return b, ok
}

func int64Field(obj map[string]any, name string) (int64, bool) {
	value, ok := field(obj, name)
	if !ok {
		return 0, false
	}
	switch x := value.(type) {
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case float64:
		const maxSafeInteger = 1<<53 - 1
		if x < -maxSafeInteger || x > maxSafeInteger || x != math.Trunc(x) {
			return 0, false
		}
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func float64Field(obj map[string]any, name string) (float64, bool) {
	value, ok := field(obj, name)
	if !ok {
		return 0, false
	}
	switch x := value.(type) {
	case json.Number:
		n, err := x.Float64()
		return n, err == nil
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func field(obj map[string]any, name string) (any, bool) {
	if value, ok := obj[name]; ok {
		return value, true
	}
	for key, value := range obj {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return nil, false
}
