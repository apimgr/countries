package swagger

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/apimgr/countries/src/common/i18n"
)

func messageKey(message string) string {
	digest := sha256.Sum256([]byte(message))
	return fmt.Sprintf("swagger.message.%x", digest[:8])
}

// LocalizeDescriptions translates every OpenAPI summary and description field.
func LocalizeDescriptions(specification map[string]interface{}, lang string) {
	var visit func(interface{})
	visit = func(value interface{}) {
		switch current := value.(type) {
		case map[string]interface{}:
			keys := make([]string, 0, len(current))
			for key := range current {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if key == "summary" || key == "description" || key == "x-description" {
					if message, ok := current[key].(string); ok {
						current[key] = i18n.Translate(lang, messageKey(message))
						continue
					}
				}
				visit(current[key])
			}
		case []interface{}:
			for _, item := range current {
				visit(item)
			}
		}
	}
	visit(specification)
}

// LocalizeSpec returns a copy of specification with translated descriptions.
func LocalizeSpec(specification map[string]interface{}, lang string) map[string]interface{} {
	copy := cloneMap(specification)
	LocalizeDescriptions(copy, strings.TrimSpace(lang))
	return copy
}

func cloneMap(source map[string]interface{}) map[string]interface{} {
	copy := make(map[string]interface{}, len(source))
	for key, value := range source {
		copy[key] = cloneValue(value)
	}
	return copy
}

func cloneValue(value interface{}) interface{} {
	switch current := value.(type) {
	case map[string]interface{}:
		return cloneMap(current)
	case []interface{}:
		copy := make([]interface{}, len(current))
		for index, item := range current {
			copy[index] = cloneValue(item)
		}
		return copy
	default:
		return value
	}
}
