package pbschema

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/pocketbase/pocketbase/core"
)

// validateCollectionRaw compares the stored JSON, retaining every unknown key.
// PocketBase's decoded Collection model intentionally drops option keys it does
// not understand, so it is insufficient for exact-schema validation.
func validateCollectionRaw(app core.App, got, want *core.Collection) error {
	var fieldsJSON, optionsJSON string
	if err := app.DB().NewQuery("SELECT fields, options FROM _collections WHERE id = {:id}").Bind(map[string]any{"id": got.Id}).Row(&fieldsJSON, &optionsJSON); err != nil {
		return fmt.Errorf("read raw collection %q: %w", got.Name, err)
	}
	actualFields, actualOptions, err := decodeRawCollection(fieldsJSON, optionsJSON)
	if err != nil {
		return fmt.Errorf("decode raw collection %q: %w", got.Name, err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		return fmt.Errorf("marshal canonical collection %q: %w", want.Name, err)
	}
	var canonical map[string]any
	if err := json.Unmarshal(wantJSON, &canonical); err != nil {
		return fmt.Errorf("decode canonical collection %q: %w", want.Name, err)
	}
	wantFields, ok := canonical["fields"].([]any)
	if !ok {
		return fmt.Errorf("canonical fields %q: %w", want.Name, errPhysicalSchemaMismatch)
	}
	delete(canonical, "id")
	delete(canonical, "name")
	delete(canonical, "type")
	delete(canonical, "system")
	delete(canonical, "fields")
	delete(canonical, "indexes")
	delete(canonical, "listRule")
	delete(canonical, "viewRule")
	delete(canonical, "createRule")
	delete(canonical, "updateRule")
	delete(canonical, "deleteRule")
	delete(canonical, "created")
	delete(canonical, "updated")
	normalizeRawFields(actualFields)
	normalizeRawFields(wantFields)
	normalizeAuthSecrets(actualOptions)
	normalizeAuthSecrets(canonical)
	nullEmptyLists(actualFields)
	nullEmptyLists(wantFields)
	nullEmptyLists(actualOptions)
	nullEmptyLists(canonical)
	if !reflect.DeepEqual(actualFields, wantFields) || !reflect.DeepEqual(actualOptions, canonical) {
		return fmt.Errorf("raw metadata differs: %w", errPhysicalSchemaMismatch)
	}
	return nil
}

func decodeRawCollection(fieldsJSON, optionsJSON string) ([]any, map[string]any, error) {
	var fields []any
	var options map[string]any
	if err := json.Unmarshal([]byte(fieldsJSON), &fields); err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal([]byte(optionsJSON), &options); err != nil {
		return nil, nil, err
	}
	return fields, options, nil
}

func normalizeRawFields(fields []any) {
	for _, raw := range fields {
		if field, ok := raw.(map[string]any); ok {
			delete(field, "id")
		}
	}
}

func normalizeAuthSecrets(options map[string]any) {
	for _, name := range []string{"authToken", "passwordResetToken", "emailChangeToken", "verificationToken", "fileToken"} {
		if token, ok := options[name].(map[string]any); ok {
			delete(token, "secret")
		}
	}
}

// nullEmptyLists rewrites every empty JSON array inside v to null, in place.
// PocketBase reads null and [] into the same empty slice, but which one it
// stores depends on the JSON encoder that wrote the row: databases created
// before PocketBase 0.40 hold null for unset lists (and for oauth2.providers),
// while 0.40's encoding/json/v2 writes []. Both spellings are the same schema.
func nullEmptyLists(v any) {
	switch value := v.(type) {
	case map[string]any:
		for key, item := range value {
			if list, ok := item.([]any); ok && len(list) == 0 {
				value[key] = nil
				continue
			}
			nullEmptyLists(item)
		}
	case []any:
		for i, item := range value {
			if list, ok := item.([]any); ok && len(list) == 0 {
				value[i] = nil
				continue
			}
			nullEmptyLists(item)
		}
	}
}
