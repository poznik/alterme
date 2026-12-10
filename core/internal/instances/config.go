package instances

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/poznik/alterme/core/internal/manifest"
)

// ConfigError reports one or more schema validation errors for module settings.
type ConfigError struct {
	Fields []manifest.FieldError
}

func (e *ConfigError) Error() string {
	if len(e.Fields) == 0 {
		return "настройки не соответствуют схеме"
	}
	return fmt.Sprintf("настройки не соответствуют схеме (%s: %s)", e.Fields[0].Path, e.Fields[0].Message)
}

type denyLoader struct{}

func (denyLoader) Load(u string) (any, error) {
	return nil, fmt.Errorf("внешняя ссылка %q в схеме настроек запрещена", u)
}

// ValidateConfig checks input against schemaRaw, applies schema defaults and
// returns the normalized JSON object. External $ref values are rejected.
func ValidateConfig(schemaRaw any, input map[string]any) (map[string]any, error) {
	normIn, err := normalizeMap(input)
	if err != nil {
		return nil, &ConfigError{Fields: []manifest.FieldError{{Path: "/", Message: err.Error()}}}
	}
	if schemaRaw == nil {
		if len(normIn) > 0 {
			return nil, &ConfigError{Fields: []manifest.FieldError{{Path: "/", Message: "модуль не принимает настроек"}}}
		}
		return map[string]any{}, nil
	}
	if err := checkNoExternalRef(schemaRaw); err != nil {
		return nil, &ConfigError{Fields: []manifest.FieldError{{Path: "/", Message: err.Error()}}}
	}
	schemaBytes, err := json.Marshal(schemaRaw)
	if err != nil {
		return nil, err
	}
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(denyLoader{})
	if err := c.AddResource("config.schema.json", schemaDoc); err != nil {
		return nil, err
	}
	s, err := c.Compile("config.schema.json")
	if err != nil {
		return nil, err
	}

	if sm, ok := schemaDoc.(map[string]any); ok {
		applyDefaults(sm, normIn)
	}

	inBytes, err := json.Marshal(normIn)
	if err != nil {
		return nil, err
	}
	inDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(inBytes))
	if err != nil {
		return nil, &ConfigError{Fields: []manifest.FieldError{{Path: "/", Message: err.Error()}}}
	}
	if err := s.Validate(inDoc); err != nil {
		fields := manifest.FieldErrors(err)
		if len(fields) == 0 {
			fields = []manifest.FieldError{{Path: "/", Message: err.Error()}}
		}
		return nil, &ConfigError{Fields: fields}
	}
	return normalizeMap(normIn)
}

func normalizeMap(m map[string]any) (map[string]any, error) {
	if m == nil {
		return map[string]any{}, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func checkNoExternalRef(v any) error {
	switch x := v.(type) {
	case map[string]any:
		if ref, ok := x["$ref"].(string); ok && !strings.HasPrefix(ref, "#") {
			return fmt.Errorf("внешняя ссылка $ref %q не разрешена", ref)
		}
		for _, sub := range x {
			if err := checkNoExternalRef(sub); err != nil {
				return err
			}
		}
	case []any:
		for _, sub := range x {
			if err := checkNoExternalRef(sub); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyDefaults(schema, target map[string]any) {
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return
	}
	for k, rawProp := range props {
		prop, ok := rawProp.(map[string]any)
		if !ok {
			continue
		}
		cur, exists := target[k]
		if !exists {
			if def, hasDef := prop["default"]; hasDef {
				target[k] = cloneJSON(def)
				cur = target[k]
				exists = true
			}
		}
		if exists {
			if subMap, ok := cur.(map[string]any); ok {
				applyDefaults(prop, subMap)
			}
		}
	}
}

func cloneJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

var (
	uidRe = regexp.MustCompile(`^[1-9][0-9]*$`)
	gidRe = regexp.MustCompile(`^[0-9]+$`)
)

// ParseUser checks that an image's Config.User is a numeric non-root user
// ("uid" or "uid:gid") and returns "uid:gid" for volume ownership.
func ParseUser(u string) (string, error) {
	u = strings.TrimSpace(u)
	if u == "" {
		return "", errors.New("в образе не задан числовой не-root USER")
	}
	uid, gid, hasGID := strings.Cut(u, ":")
	if !uidRe.MatchString(uid) {
		return "", fmt.Errorf("пользователь образа %q должен быть числовым не-root UID", u)
	}
	if !hasGID {
		return uid + ":" + uid, nil
	}
	if !gidRe.MatchString(gid) {
		return "", fmt.Errorf("группа образа %q должна быть числовым GID", u)
	}
	return uid + ":" + gid, nil
}

const (
	defaultMemoryBytes int64 = 256 << 20
	maxMemoryBytes     int64 = 4 << 30
	defaultNanoCPUs    int64 = 500_000_000
	maxNanoCPUs        int64 = 4_000_000_000
)

// ParseResources converts manifest resources to Docker Memory and NanoCPUs,
// enforcing defaults (256 MB, 0.5 CPU) and upper bounds (4 GB, 4 CPU).
func ParseResources(r manifest.Resources) (memory int64, nanoCPUs int64, err error) {
	memory = defaultMemoryBytes
	if r.Memory != "" {
		memory, err = parseMemory(r.Memory)
		if err != nil {
			return 0, 0, err
		}
		if memory > maxMemoryBytes {
			return 0, 0, fmt.Errorf("память %s превышает потолок 4 ГБ", r.Memory)
		}
	}
	nanoCPUs = defaultNanoCPUs
	if r.CPU > 0 {
		if r.CPU > 4 {
			return 0, 0, fmt.Errorf("CPU %g превышает потолок 4", r.CPU)
		}
		nanoCPUs = int64(r.CPU * 1e9)
	}
	return memory, nanoCPUs, nil
}

func parseMemory(s string) (int64, error) {
	s = strings.TrimSpace(s)
	var mult int64 = 1
	numStr := s
	for _, unit := range []struct {
		suffix string
		mult   int64
	}{
		{"Gi", 1 << 30}, {"GB", 1000 * 1000 * 1000}, {"G", 1 << 30},
		{"Mi", 1 << 20}, {"MB", 1000 * 1000}, {"M", 1 << 20},
		{"Ki", 1 << 10}, {"KB", 1000}, {"K", 1 << 10},
	} {
		if strings.HasSuffix(s, unit.suffix) {
			numStr = strings.TrimSuffix(s, unit.suffix)
			mult = unit.mult
			break
		}
	}
	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("некорректный объём памяти %q", s)
	}
	if n > maxMemoryBytes/mult {
		return 0, fmt.Errorf("память %q превышает потолок 4 ГБ", s)
	}
	return n * mult, nil
}
