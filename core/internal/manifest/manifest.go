// Package manifest reads module manifests and the catalog index, compares the
// catalog copy of a manifest with the file in the image and derives from a
// manifest everything the core grants: bus rights, links for files, streams
// and the consent text. See docs/contracts/manifest.md and
// docs/core-instances.md.
package manifest

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// Copies of contracts/manifest/v1 and contracts/catalog/v1; a test keeps them
// equal to the originals.
//
//go:embed schemas/*.schema.json
var schemaFiles embed.FS

var (
	manifestSchema = mustCompile("manifest.schema.json")
	indexSchema    = mustCompile("index.schema.json")
)

func mustCompile(name string) *jsonschema.Schema {
	b, err := schemaFiles.ReadFile("schemas/" + name)
	if err != nil {
		panic(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name, doc); err != nil {
		panic(err)
	}
	s, err := c.Compile(name)
	if err != nil {
		panic(err)
	}
	return s
}

// Manifest is a module manifest. Only the fields the core acts on are typed;
// Raw keeps the whole document for the comparison with the image.
type Manifest struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	Name      string    `json:"name"`
	Summary   string    `json:"summary"`
	Kind      string    `json:"kind"`
	License   string    `json:"license"`
	Image     string    `json:"image"`
	Instances string    `json:"instances"`
	Provides  Provides  `json:"provides"`
	Uses      Uses      `json:"uses"`
	Data      Data      `json:"data"`
	Config    any       `json:"config,omitempty"`
	Secrets   []Secret  `json:"secrets,omitempty"`
	Resources Resources `json:"resources"`
	Network   Network   `json:"network"`
	Storage   Storage   `json:"storage"`
	Backup    []string  `json:"backup,omitempty"`
	UI        *UI       `json:"ui,omitempty"`

	Raw map[string]any `json:"-"`
}

// Provides is what a module gives others.
type Provides struct {
	Events []string `json:"events,omitempty"`
	RPC    []RPC    `json:"rpc,omitempty"`
	Tools  []Tool   `json:"tools,omitempty"`
}

// Uses is what a module calls.
type Uses struct {
	RPC    []RPC    `json:"rpc,omitempty"`
	Events []string `json:"events,omitempty"`
	AI     []AI     `json:"ai,omitempty"`
}

// RPC is an interface with its methods. In uses.rpc no methods means all.
type RPC struct {
	Interface string   `json:"interface"`
	Methods   []string `json:"methods,omitempty"`
	Optional  bool     `json:"optional,omitempty"`
}

// Tool is a model tool the module declares.
type Tool struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Act         string          `json:"act,omitempty"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input"`
}

// AI is an operation of the AI router.
type AI struct {
	Op   string `json:"op"`
	Kind string `json:"kind"`
	Mode string `json:"mode,omitempty"`
}

// SyncLLM identifies operations routed by llm.v1.complete.
func (a AI) SyncLLM() bool {
	return a.Kind == "llm" && (a.Mode == "" || a.Mode == "sync")
}

// JobLLM identifies background operations: llm.v1.submit, then llm.v1.result.
func (a AI) JobLLM() bool {
	return a.Kind == "llm" && a.Mode == "job"
}

// llmMethods are the router methods an operation is called through.
func (a AI) llmMethods() []string {
	switch {
	case a.SyncLLM():
		return []string{"complete"}
	case a.JobLLM():
		return []string{"result", "submit"}
	}
	return nil
}

// Data is the access to user data.
type Data struct {
	Access string `json:"access"`
	Owner  bool   `json:"owner,omitempty"`
}

// Secret is a secret the module asks for.
type Secret struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Setup string `json:"setup,omitempty"`
}

// Resources are the limits the module asks for.
type Resources struct {
	Memory string  `json:"memory,omitempty"`
	CPU    float64 `json:"cpu,omitempty"`
}

// Network is the internet the module asks for.
type Network struct {
	Internet []string `json:"internet,omitempty"`
}

// Storage lists the storage resources requested by the module.
type Storage struct {
	Volume   bool `json:"volume,omitempty"`
	Database bool `json:"database,omitempty"`
	Inbox    bool `json:"inbox,omitempty"`
}

// BackupVolume reports whether the module has a volume included in backups.
func (m *Manifest) BackupVolume() bool {
	return m.Storage.Volume && slices.Contains(m.Backup, "volume")
}

// BackupDatabase reports whether the module has a database included in backups.
func (m *Manifest) BackupDatabase() bool {
	return m.Storage.Database && slices.Contains(m.Backup, "database")
}

// UI describes the module's server-rendered pages.
type UI struct {
	Port  int      `json:"port"`
	Pages []UIPage `json:"pages"`
}

// UIPage names a page at an absolute path on the module server.
type UIPage struct {
	Form  bool   `json:"form,omitempty"`
	Path  string `json:"path"`
	Title string `json:"title"`
}

// ErrInvalid wraps every schema or format error.
var ErrInvalid = errors.New("manifest: invalid")

// Parse reads a manifest from its JSON copy, checking it against the schema.
func Parse(b []byte) (*Manifest, error) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return fromDoc(doc)
}

// ParseYAML reads alterme.yaml as it lies in an image.
func ParseYAML(b []byte) (*Manifest, error) {
	var doc any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	// YAML numbers and maps in the shapes JSON gives.
	j, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return Parse(j)
}

func fromDoc(doc any) (*Manifest, error) {
	if err := manifestSchema.Validate(doc); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, firstError(err))
	}
	raw, ok := doc.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: not an object", ErrInvalid)
	}
	j, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(j, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	m.Raw = normalize(raw).(map[string]any)
	return &m, nil
}

// normalize turns numbers into float64, as encoding/json decodes them.
func normalize(v any) any {
	j, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(j, &out)
	return out
}

func firstError(err error) string {
	fe := FieldErrors(err)
	if len(fe) == 0 {
		return err.Error()
	}
	return fe[0].Path + ": " + fe[0].Message
}

// FieldError is a schema error at a JSON pointer of the instance.
type FieldError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// FieldErrors flattens a schema validation error to the failed fields.
func FieldErrors(err error) []FieldError {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var out []FieldError
	for _, u := range ve.BasicOutput().Errors {
		if u.Error == nil {
			continue
		}
		msg := u.Error.String()
		if strings.HasPrefix(msg, "validation failed") {
			continue // a wrapper around the errors below it
		}
		path := u.InstanceLocation
		if path == "" {
			path = "/"
		}
		out = append(out, FieldError{Path: path, Message: msg})
	}
	return out
}

var digestRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// Repository is the image without its digest.
func Repository(image string) string { return digestRe.ReplaceAllString(image, "") }

// Pinned reports whether the image carries a digest.
func Pinned(image string) bool { return digestRe.MatchString(image) }

// SameAsImage compares the catalog copy with the manifest found in the image:
// every field equal, the image by repository only.
func SameAsImage(catalog, inImage *Manifest) error {
	a := copyMap(catalog.Raw)
	b := copyMap(inImage.Raw)
	a["image"] = Repository(fmt.Sprint(a["image"]))
	b["image"] = Repository(fmt.Sprint(b["image"]))
	if reflect.DeepEqual(a, b) {
		return nil
	}
	for k := range union(a, b) {
		if !reflect.DeepEqual(a[k], b[k]) {
			return fmt.Errorf("манифест в образе не совпадает с каталогом: поле %s", k)
		}
	}
	return errors.New("манифест в образе не совпадает с каталогом")
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func union(a, b map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// Index is the catalog index: one manifest per module version.
type Index struct {
	Modules []*Manifest
}

// ParseIndex reads catalog/index.json; every entry must be a manifest pinned
// by digest, and id with version must be unique.
func ParseIndex(b []byte) (*Index, error) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: index: %v", ErrInvalid, err)
	}
	if err := indexSchema.Validate(doc); err != nil {
		return nil, fmt.Errorf("%w: index: %s", ErrInvalid, firstError(err))
	}
	entries := doc.(map[string]any)["modules"].([]any)
	idx := &Index{}
	seen := map[string]bool{}
	for i, e := range entries {
		m, err := fromDoc(e)
		if err != nil {
			return nil, fmt.Errorf("index: module %d: %w", i, err)
		}
		key := m.ID + "@" + m.Version
		if seen[key] {
			return nil, fmt.Errorf("%w: index: %s twice", ErrInvalid, key)
		}
		seen[key] = true
		idx.Modules = append(idx.Modules, m)
	}
	return idx, nil
}

// Find returns a module version from the index.
func (x *Index) Find(id, version string) (*Manifest, bool) {
	for _, m := range x.Modules {
		if m.ID == id && m.Version == version {
			return m, true
		}
	}
	return nil, false
}
