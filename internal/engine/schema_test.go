package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/esu-rs/ace/internal/compaction"
	"github.com/esu-rs/ace/internal/hitl"
	"github.com/esu-rs/ace/internal/session"
)

// jsonFieldNames returns the JSON names of t's fields, including embedded ones.
func jsonFieldNames(t reflect.Type) map[string]bool {
	names := make(map[string]bool)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			for n := range jsonFieldNames(f.Type) {
				names[n] = true
			}
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		names[name] = true
	}
	return names
}

// TestToolSchemaPropertiesAreAccepted checks that every top-level property a
// tool schema advertises is a field of the type its arguments are decoded
// into; decodeToolArgs rejects unknown fields, so a mismatch would make a
// documented argument fail.
func TestToolSchemaPropertiesAreAccepted(t *testing.T) {
	decoders := map[string]reflect.Type{
		"shell":           reflect.TypeOf(shellArgs{}),
		"view_attachment": reflect.TypeOf(viewAttachmentArgs{}),
		"session_history": reflect.TypeOf(session.HistoryQuery{}),
		"compact_context": reflect.TypeOf(compaction.Plan{}),
		"update_board":    reflect.TypeOf(hitl.BoardUpdate{}),
		"present_visual":  reflect.TypeOf(hitl.VisualPanel{}),
		"decision_prompt": reflect.TypeOf(hitl.DecisionSpec{}),
	}
	for _, td := range ToolDefinitions() {
		typ, ok := decoders[td.Name]
		if !ok {
			t.Fatalf("no decoder type registered for tool %q", td.Name)
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(td.Parameters, &schema); err != nil {
			t.Fatalf("tool %q schema: %v", td.Name, err)
		}
		fields := jsonFieldNames(typ)
		for prop := range schema.Properties {
			if !fields[prop] {
				t.Errorf("tool %q advertises property %q, which its decoder %v rejects", td.Name, prop, typ)
			}
		}
	}
}

// TestToolSchemaObjectsDeclareWhatTheyAccept checks that every object in a tool
// schema either lists its properties or explicitly allows any. Some providers
// let the model write only what the schema declares, so an object with neither
// always arrives empty.
func TestToolSchemaObjectsDeclareWhatTheyAccept(t *testing.T) {
	var walk func(path string, node any)
	walk = func(path string, node any) {
		switch n := node.(type) {
		case map[string]any:
			if n["type"] == "object" {
				_, listed := n["properties"]
				extra, set := n["additionalProperties"]
				if !listed && (!set || extra == false) {
					t.Errorf("%s: object with neither properties nor additionalProperties", path)
				}
			}
			for k, v := range n {
				walk(path+"."+k, v)
			}
		case []any:
			for i, v := range n {
				walk(fmt.Sprintf("%s[%d]", path, i), v)
			}
		}
	}
	for _, td := range ToolDefinitions() {
		var schema any
		if err := json.Unmarshal(td.Parameters, &schema); err != nil {
			t.Fatalf("tool %q schema: %v", td.Name, err)
		}
		walk(td.Name, schema)
	}
}
