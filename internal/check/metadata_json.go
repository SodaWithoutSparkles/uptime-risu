package check

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
)

// JSON rich-metadata bounds (§5.5). They are enforced before the map is handed
// to the engine, so the results row can never hold an object above the cap.
const (
	// metadataJSONMaxKeys bounds the number of top-level scalar values kept.
	metadataJSONMaxKeys = 32
	// metadataJSONValueLimit bounds the JSON encoding of one value. An
	// oversize value is dropped, not truncated: a truncated value would be a
	// different value.
	metadataJSONValueLimit = 1 << 10
	// metadataJSONTotalLimit bounds the JSON encoding of the whole map.
	metadataJSONTotalLimit = 8 << 10
)

// JSON extraction warnings. Like the ICMP extraction warning they are
// diagnostic only: they never change OK or Class (§5.5).
const (
	// WarningJSONMetadataInvalid is recorded when the body or stdout does not
	// hold exactly one complete JSON object: malformed, truncated or
	// duplicate-key JSON, or trailing data. No metadata is recorded.
	WarningJSONMetadataInvalid = "metadata.json_invalid"
	// WarningJSONMetadataPartial is recorded when the object parsed but some
	// values were skipped: null, a compound value, or a value or key beyond a
	// metadata cap. The values that fit are still recorded.
	WarningJSONMetadataPartial = "metadata.json_partial"
)

// jsonMetadata parses one complete JSON object and returns its top-level
// string, number and boolean values as the monitor's rich metadata (§5.5).
//
// Null and compound values are skipped, as are values beyond the key, value and
// total caps; any skip is reported through the second return value. A parse
// failure yields no metadata at all and WarningJSONMetadataInvalid. Numbers are
// decoded with UseNumber, so their literal text is preserved exactly rather
// than rounded through float64.
//
// The returned warning is "" when the whole object was recorded. Callers attach
// it to Outcome.Warning; it never changes OK or Class.
func jsonMetadata(data []byte) (map[string]any, string) {
	values, partial, ok := parseJSONObject(data)
	if !ok {
		return map[string]any{}, WarningJSONMetadataInvalid
	}

	// Sorting the keys makes which values survive a cap deterministic,
	// independent of the object's textual key order.
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	metadata := make(map[string]any, len(keys))
	for _, key := range keys {
		if len(metadata) >= metadataJSONMaxKeys {
			partial = true
			break
		}
		encoded, err := json.Marshal(values[key])
		if err != nil || len(encoded) > metadataJSONValueLimit {
			partial = true
			continue
		}
		metadata[key] = values[key]
		if metadataJSONSize(metadata) > metadataJSONTotalLimit {
			delete(metadata, key)
			partial = true
		}
	}

	if partial {
		return metadata, WarningJSONMetadataPartial
	}
	return metadata, ""
}

// parseJSONObject reads exactly one JSON object from data. It reports the
// top-level values map, whether any value was skipped, and whether the input
// was valid. A duplicate key is invalid at any nesting depth: two values for
// one key would make the recorded metadata depend on decoder policy rather
// than the document, and a skipped compound value must not be used to smuggle
// one past the check.
func parseJSONObject(data []byte) (map[string]any, bool, bool) {
	if !duplicateKeyFree(data) {
		return nil, false, false
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, false, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false, false
	}

	values := make(map[string]any)
	partial := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false, false
		}
		key, ok := tok.(string)
		if !ok {
			return nil, false, false
		}

		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false, false
		}
		value, keep, scalar := jsonScalar(raw)
		if !scalar || !keep {
			partial = true
			continue
		}
		values[key] = value
	}

	// The object's closing brace.
	if _, err := dec.Token(); err != nil {
		return nil, false, false
	}
	// Anything but whitespace after the object is trailing data, so the input
	// is not one complete JSON object.
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, false
	}
	return values, partial, true
}

// duplicateKeyFree reports whether data holds one JSON value in which no object
// repeats a key. It walks every object and array, so a duplicate inside a
// compound value is found even though that value is skipped from the recorded
// metadata. Malformed input is reported as false too; the caller treats both
// as invalid.
//
// The walk is needed because encoding/json resolves a duplicate key by keeping
// the last value, silently: without it a document's meaning would depend on
// decoder policy, and the top-level loop alone would never see a duplicate
// nested inside a value it skips.
func duplicateKeyFree(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	// Number literals are irrelevant here; UseNumber keeps a huge exponent
	// from failing the walk as a float64 range error.
	dec.UseNumber()
	return jsonValueUnique(dec)
}

// jsonValueUnique consumes one JSON value from dec and reports whether every
// object in it has unique keys.
func jsonValueUnique(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		// A scalar holds no keys.
		return true
	}

	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return false
			}
			key, ok := keyTok.(string)
			if !ok {
				return false
			}
			if _, duplicate := seen[key]; duplicate {
				return false
			}
			seen[key] = struct{}{}
			if !jsonValueUnique(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for dec.More() {
			if !jsonValueUnique(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}

// jsonScalar classifies one top-level value. keep is false for null (a scalar
// this extractor skips); scalar is false for an object or array. Numbers keep
// their literal text through json.Number.
func jsonScalar(raw json.RawMessage) (value any, keep, scalar bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, false
	}
	switch trimmed[0] {
	case '{', '[':
		return nil, false, false
	case 'n': // null
		return nil, false, true
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return nil, false, false
		}
		return b, true, true
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, false, false
		}
		return s, true, true
	default:
		return json.Number(string(trimmed)), true, true
	}
}

// metadataJSONSize returns the JSON-encoded size of a metadata map.
func metadataJSONSize(md map[string]any) int {
	encoded, err := json.Marshal(md)
	if err != nil {
		return 0
	}
	return len(encoded)
}
