package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// validador minimo de JSON Schema (subconjunto usado por apps/app.schema.json).
type sv struct{ root map[string]any }

func (v sv) resolve(s map[string]any) map[string]any {
	if ref, ok := s["$ref"].(string); ok {
		cur := any(v.root)
		for _, p := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			cur = cur.(map[string]any)[p]
		}
		return cur.(map[string]any)
	}
	return s
}

func (v sv) check(path string, s map[string]any, x any) []string {
	s = v.resolve(s)
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, path+": "+fmt.Sprintf(f, a...)) }
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, c := range e {
			found = found || reflect.DeepEqual(c, x)
		}
		if !found {
			add("valor %v fuera de enum %v", x, e)
		}
	}
	switch t, _ := s["type"].(string); t {
	case "object":
		m, ok := x.(map[string]any)
		if !ok {
			return append(errs, path+": se esperaba objeto")
		}
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if _, has := m[r.(string)]; !has {
					add("falta %q", r)
				}
			}
		}
		if mp, ok := s["minProperties"].(float64); ok && float64(len(m)) < mp {
			add("minProperties")
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			ps, known := props[k].(map[string]any)
			if !known {
				if ap, ok := s["additionalProperties"].(bool); ok && !ap {
					add("propiedad no permitida por el esquema: %q", k)
				}
				continue
			}
			errs = append(errs, v.check(path+"."+k, ps, m[k])...)
		}
	case "array":
		a, ok := x.([]any)
		if !ok {
			return append(errs, path+": se esperaba array")
		}
		if mi, ok := s["minItems"].(float64); ok && float64(len(a)) < mi {
			add("minItems")
		}
		if u, _ := s["uniqueItems"].(bool); u {
			seen := map[string]bool{}
			for _, it := range a {
				k := fmt.Sprint(it)
				if seen[k] {
					add("duplicado %s", k)
				}
				seen[k] = true
			}
		}
		if is, ok := s["items"].(map[string]any); ok {
			for i, it := range a {
				errs = append(errs, v.check(fmt.Sprintf("%s[%d]", path, i), is, it)...)
			}
		}
	case "string":
		str, ok := x.(string)
		if !ok {
			return append(errs, path+": se esperaba string")
		}
		if p, ok := s["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(str) {
			add("%q no cumple %s", str, p)
		}
		if n, ok := s["not"].(map[string]any); ok {
			if p, ok := n["pattern"].(string); ok && regexp.MustCompile(p).MatchString(str) {
				add("%q no debe cumplir %s", str, p)
			}
		}
		if ml, ok := s["minLength"].(float64); ok && float64(len(str)) < ml {
			add("minLength")
		}
	case "boolean":
		if _, ok := x.(bool); !ok {
			add("se esperaba boolean")
		}
	case "integer":
		n, ok := x.(int)
		if !ok {
			return append(errs, path+": se esperaba integer")
		}
		if mn, ok := s["minimum"].(float64); ok && float64(n) < mn {
			add("%d < minimum", n)
		}
		if mx, ok := s["maximum"].(float64); ok && float64(n) > mx {
			add("%d > maximum", n)
		}
	}
	return errs
}

func yamlTags(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("yaml"), ",")[0]
		if tag != "" && tag != "-" {
			out = append(out, tag)
		}
	}
	sort.Strings(out)
	return out
}

func keysOf(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestRealHub carga el app-hub real (EXECUTOR_TEST_HUB_ROOT) y lo compara con apps/app.schema.json.
func TestRealHub(t *testing.T) {
	root := os.Getenv("EXECUTOR_TEST_HUB_ROOT")
	if root == "" {
		root = "../../../app-hub"
	}
	schemaPath := filepath.Join(root, "apps", "app.schema.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Skipf("hub real no disponible (%v); define EXECUTOR_TEST_HUB_ROOT", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	cat, err := Load(root)
	if err != nil {
		t.Fatalf("el executor no acepta el catalogo real: %v", err)
	}
	if len(cat.Apps) == 0 {
		t.Fatal("catalogo vacio")
	}
	// 1) cada app.yaml cumple el esquema
	v := sv{root: schema}
	for dir, b := range cat.Sources {
		var x any
		if err := yaml.Unmarshal(b, &x); err != nil {
			t.Fatal(err)
		}
		for _, e := range v.check(dir, schema, x) {
			t.Error(e)
		}
	}
	// 2) los campos del esquema son exactamente los que entiende el executor
	if got, want := yamlTags(reflect.TypeOf(App{})), keysOf(schema["properties"].(map[string]any)); !reflect.DeepEqual(got, want) {
		t.Errorf("campos de app: executor %v, esquema %v", got, want)
	}
	envSchema := schema["$defs"].(map[string]any)["environment"].(map[string]any)
	if got, want := yamlTags(reflect.TypeOf(Env{})), keysOf(envSchema["properties"].(map[string]any)); !reflect.DeepEqual(got, want) {
		t.Errorf("campos de entorno: executor %v, esquema %v", got, want)
	}
	capEnum := envSchema["properties"].(map[string]any)["capabilities"].(map[string]any)["items"].(map[string]any)["enum"].([]any)
	if len(capEnum) != len(knownCapabilities) {
		t.Errorf("capabilities del esquema %v != executor %v", capEnum, knownCapabilities)
	}
	for _, c := range capEnum {
		if !knownCapabilities[c.(string)] {
			t.Errorf("capability %v no soportada por el executor", c)
		}
	}
	// 3) semantica de los campos nuevos y ficheros referenciados
	self := 0
	for _, d := range cat.All() {
		if d.Env.SelfManaged {
			self++
			if d.Env.HasCapability("pause") {
				t.Errorf("%s: selfManaged con pause", d.ID)
			}
		}
		for _, f := range d.Env.Files {
			if _, err := os.Stat(filepath.Join(d.Env.AbsDir, f)); err != nil {
				t.Errorf("%s: compose inexistente: %v", d.ID, err)
			}
		}
	}
	if d, ok := cat.Deployment("appadministration:pro"); !ok || !d.Env.SelfManaged || !d.Env.Autostart {
		t.Errorf("appadministration:pro debe ser selfManaged y autostart: %+v", d.Env)
	}
	if d, ok := cat.Deployment("libreria:pre"); !ok || d.App.Dir != "libreria-punto-aparte" || d.Env.Autostart || !d.Env.HasCapability("pause") {
		t.Errorf("libreria:pre inesperado: %+v", d)
	}
	t.Logf("hub real OK: %d apps, %d despliegues, %d selfManaged", len(cat.Apps), len(cat.All()), self)
}

func TestSelfManagedAndSnapshot(t *testing.T) {
	root := t.TempDir()
	write(t, root, "libreria", strings.Replace(good, "autostart: true\n    capabilities: [pause]", "autostart: true\n    selfManaged: true\n    capabilities: []", 1))
	write(t, root, "db", db)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := c.Deployment("libreria:pro"); !d.Env.SelfManaged {
		t.Fatal("selfManaged no leido")
	}
	b, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := LoadSnapshot(root, b)
	if err != nil || len(c2.Apps) != 2 {
		t.Fatalf("snapshot: %v", err)
	}
	if _, err := LoadSnapshot(root, []byte(`{"files":{"../x":"id: x"}}`)); err == nil {
		t.Fatal("debe rechazar directorios inseguros")
	}
}

func TestIDMayDifferFromDir(t *testing.T) {
	root := t.TempDir()
	write(t, root, "libreria-punto-aparte", strings.Replace(good, "dependsOn: [db]", "dependsOn: []", 1))
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Apps["libreria"].Dir != "libreria-punto-aparte" {
		t.Fatal("Dir no registrado")
	}
}
