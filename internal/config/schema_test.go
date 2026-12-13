package config

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/sdougbrown/paddock/internal/initcfg"
)

func TestDocumentSchemaShape(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	for _, doc := range []struct {
		name string
		typ  reflect.Type
	}{
		{"project-v1", reflect.TypeFor[Project]()},
		{"profile", reflect.TypeFor[Profile]()},
		{"spec", reflect.TypeFor[Spec]()},
	} {
		t.Run(doc.name, func(t *testing.T) {
			s, err := compiler.Compile(filepath.Join("..", "..", "schemas", doc.name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			checkSchemaType(t, doc.name, doc.typ, s)
			switch doc.name {
			case "project-v1":
				if s.Properties["version"].Const == nil {
					t.Error("a versioned schema must pin exactly one version")
				}
			case "profile":
				checkSchemaEnum(t, s.Properties["engine"], engines)
				checkSchemaEnum(t, s.Properties["network"].Properties["policy"], append(initcfg.Policies(), ""))
			}
		})
	}
}

func checkSchemaEnum(t *testing.T, s *jsonschema.Schema, want []string) {
	t.Helper()
	var got []string
	if s.Enum != nil {
		for _, value := range s.Enum.Values {
			str, ok := value.(string)
			if !ok {
				t.Fatalf("%s: enum value %v is not a string", s.Location, value)
			}
			got = append(got, str)
		}
	}
	slices.Sort(got)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s: enum %q, want %q", s.Location, got, want)
	}
}

func checkSchemaType(t *testing.T, path string, typ reflect.Type, s *jsonschema.Schema) {
	t.Helper()
	if s == nil {
		t.Fatalf("%s: missing schema for %v", path, typ)
	}
	if s.Ref != nil {
		s = s.Ref
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	var want string
	switch typ.Kind() {
	case reflect.String:
		want = "string"
	case reflect.Int:
		want = "integer"
	case reflect.Slice:
		want = "array"
		items, _ := s.Items.(*jsonschema.Schema)
		checkSchemaType(t, path+"[]", typ.Elem(), items)
	case reflect.Map:
		want = "object"
		values, _ := s.AdditionalProperties.(*jsonschema.Schema)
		checkSchemaType(t, path+".*", typ.Elem(), values)
	case reflect.Struct:
		want = "object"
		if s.AdditionalProperties != false {
			t.Errorf("%s: unknown keys must be refused", path)
		}
		n := 0
		for _, field := range reflect.VisibleFields(typ) {
			key := field.Tag.Get("toml")
			if field.Anonymous && key == "" {
				continue // The embedded workspace's own fields are flattened.
			}
			if key == "hooks" && (typ == reflect.TypeFor[Profile]() || typ == reflect.TypeFor[Spec]()) {
				continue // Recognized for a targeted refusal, not a supported field.
			}
			if key == "" {
				t.Fatalf("%s: no TOML tag on %s", path, field.Name)
			}
			n++
			checkSchemaType(t, path+"."+key, field.Type, s.Properties[key])
		}
		if len(s.Properties) != n {
			t.Errorf("%s: schema declares %d fields, config has %d supported fields", path, len(s.Properties), n)
		}
	default:
		t.Fatalf("%s: unsupported config type %v", path, typ)
	}
	if s.Types == nil || !slices.Equal(s.Types.ToStrings(), []string{want}) {
		t.Errorf("%s: schema type %v, want %q", path, s.Types, want)
	}
}
