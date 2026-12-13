package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Instance is an installed module: its name and manifest.
type Instance struct {
	Name     string
	Manifest *Manifest
}

// Permissions of a bus user. A subscribe entry "subject group" allows only a
// queue subscription in that group.
type Permissions struct {
	Publish        []string
	Subscribe      []string
	AllowResponses bool
}

var instanceRe = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// Reserved instance names: the core's own inbox, the system area and the gatekeeper.
var reserved = map[string]bool{"core": true, "sys": true, "gate": true}

// MaxInstanceName is the longest instance name.
const MaxInstanceName = 24

// ValidInstanceName reports whether name may name an instance.
func ValidInstanceName(name string) error {
	switch {
	case !instanceRe.MatchString(name):
		return fmt.Errorf("имя — латиница в нижнем регистре, цифры и одиночные дефисы, начинается с буквы")
	case len(name) > MaxInstanceName:
		return fmt.Errorf("имя длиннее %d знаков", MaxInstanceName)
	case reserved[name]:
		return fmt.Errorf("имя %q занято", name)
	}
	return nil
}

// splitInterface turns "raw.v1" into "raw" and "v1".
func splitInterface(iface string) (string, string) {
	i := strings.LastIndex(iface, ".")
	return iface[:i], iface[i+1:]
}

func rpcSubject(iface, method string) string {
	name, ver := splitInterface(iface)
	return "rpc." + name + "." + ver + "." + method
}

func collectorMethod(method string) bool {
	return method == "sources.check" || method == "receipts.get"
}

// A dotted method can also spell an addressed call. Check the final subject
// so that neither form can recreate a disabled collector endpoint.
func reservedCollectorSubject(subject string) bool {
	method, raw := strings.CutPrefix(subject, "rpc.raw.v1.")
	if !raw {
		return false
	}
	last := strings.LastIndexByte(method, '.')
	return collectorMethod(method) || last >= 0 && collectorMethod(method[:last])
}

// EventSubject is the address an instance publishes an event type on.
func EventSubject(eventType, instance string) string { return "evt." + eventType + "." + instance }

// StreamName is the stream of an event type: raw.record.v1 → RAW_RECORD_V1.
func StreamName(eventType string) string {
	return strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(eventType))
}

// StreamSubjects are the addresses of the stream of an event type.
func StreamSubjects(eventType string) []string { return []string{"evt." + eventType + ".*"} }

// ConsumerName is the durable consumer of an instance for an event type.
func ConsumerName(instance, eventType string) string {
	return instance + "--" + strings.ReplaceAll(eventType, ".", "-")
}

// Bucket is the inbox bucket of an instance.
func Bucket(instance string) string { return "in-" + instance }

// DeadLetterStream holds dead letters of every instance.
const DeadLetterStream = "DEAD_LETTER"

// GateStream holds pass audit events published by the gatekeeper.
const GateStream = "AUDIT_PASS_V1"

// GateSubjects are the subjects of the pass audit stream.
var GateSubjects = []string{"evt.audit.pass.v1.*"}

// providesMethod reports whether m answers method of iface.
func (m *Manifest) providesMethod(iface, method string) bool {
	for _, r := range m.Provides.RPC {
		if r.Interface == iface {
			for _, x := range r.Methods {
				if x == method {
					return true
				}
			}
		}
	}
	return false
}

// providedMethods lists the methods of iface m answers.
func (m *Manifest) providedMethods(iface string) []string {
	for _, r := range m.Provides.RPC {
		if r.Interface == iface {
			return r.Methods
		}
	}
	return nil
}

func (m *Manifest) usesEvent(t string) bool { return contains(m.Uses.Events, t) }

func (m *Manifest) providesInterface(iface string) bool { return m.providedMethods(iface) != nil }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// calledMethods are the methods self calls of iface: the listed ones, or every
// method the installed providers answer.
func calledMethods(r RPC, all []Instance) []string {
	if len(r.Methods) > 0 {
		return r.Methods
	}
	set := map[string]bool{}
	for _, inst := range all {
		for _, m := range inst.Manifest.providedMethods(r.Interface) {
			set[m] = true
		}
	}
	return sortedKeys(set)
}

// The requester chooses the reply address. Limit replies to caller inboxes
// instead of letting an incoming message grant arbitrary publish permissions.
func canCall(caller, provider *Manifest) bool {
	if caller.callsAssistant() && provider.answersAssistant() {
		return true
	}
	if provider.ID == "ai-router" {
		for _, op := range caller.Uses.AI {
			methods := op.llmMethods()
			if len(methods) > 0 && provider.providesMethod("llm.v1", methods[0]) {
				return true
			}
		}
	}
	for _, r := range caller.Uses.RPC {
		if r.Interface == "assistant.v1" || r.Interface == "core.v1" {
			continue
		}
		if r.Interface == "llm.v1" || (r.Interface == "llm-provider.v1" && caller.ID != "ai-router") {
			continue
		}
		for _, p := range provider.Provides.RPC {
			if p.Interface != r.Interface {
				continue
			}
			for _, method := range p.Methods {
				if r.Interface == "raw.v1" && !caller.mayCallRaw(method) {
					continue
				}
				if len(r.Methods) == 0 || contains(r.Methods, method) {
					return true
				}
			}
		}
	}
	return false
}

func (m *Manifest) callsAssistant() bool {
	return m.Kind == "channel" && m.usesMethod("assistant.v1", "message")
}

func (m *Manifest) answersAssistant() bool {
	return m.Kind == "assistant" && m.providesMethod("assistant.v1", "message")
}

func (m *Manifest) usesMethod(iface, method string) bool {
	for _, r := range m.Uses.RPC {
		if r.Interface == iface && contains(r.Methods, method) {
			return true
		}
	}
	return false
}

// PressesButtons reports whether a channel forwards button presses to executors
// (decision 125): it may ask the gatekeeper for press passes.
func (m *Manifest) PressesButtons() bool {
	if !m.IsChannel() {
		return false
	}
	for _, r := range m.Uses.RPC {
		if r.Interface == "button.v1" {
			return true
		}
	}
	return false
}

// IsDelivery reports whether the module chooses routes for outgoing messages.
func (m *Manifest) IsDelivery() bool { return m.Kind == "delivery" }

// IsChannel also covers legacy modules providing channel capabilities.
func (m *Manifest) IsChannel() bool {
	return m.providesInterface("channel.v1") || m.callsAssistant()
}

func (m *Manifest) CanListTools() bool {
	return m.Kind == "assistant" && m.usesMethod("core.v1", "tools.list")
}

// ReadTools limits discovery to supported raw methods actually served.
func (m *Manifest) ReadTools() []Tool {
	var out []Tool
	if m.ID == "raw" && m.Data.Owner {
		for _, t := range m.Provides.Tools {
			if t.Kind == "read" && (t.Name == "records.search" || t.Name == "records.thread") && m.providesMethod("raw.v1", t.Name) {
				out = append(out, t)
			}
		}
	}
	return out
}

func (m *Manifest) mayCallRaw(method string) bool {
	if collectorMethod(method) {
		return m.Kind == "collector"
	}
	return m.Kind != "collector" && m.Data.Access != "none"
}

// Rights are the bus permissions of self among all installed instances (self
// included). For sender-bound calls only the provider subscribes across identities.
// See docs/core-instances.md, "Учётка модуля".
func Rights(self Instance, all []Instance) Permissions {
	s, m := self.Name, self.Manifest
	pub := map[string]bool{
		"_INBOX.core.>":                       true,
		"sys." + s + ".>":                     true,
		EventSubject("sys.dead-letter.v1", s): true,
		"$JS.API.STREAM.NAMES":                true,
	}
	if m.Data.Owner {
		pub["_INBOX.gate.>"] = true
	}
	for _, caller := range all {
		if canCall(caller.Manifest, m) {
			pub["_INBOX."+caller.Name+".>"] = true
		}
	}
	sub := map[string]bool{
		"_INBOX." + s + ".>": true,
		"sys." + s + ".>":    true,
	}
	for _, r := range m.Provides.RPC {
		if r.Interface == "core.v1" || r.Interface == "assistant.v1" {
			continue
		}
		name, ver := splitInterface(r.Interface)
		for _, method := range r.Methods {
			base := rpcSubject(r.Interface, method)
			if r.Interface == "llm.v1" {
				if m.ID == "ai-router" && (method == "complete" || method == "submit" || method == "result") {
					sub[base+"._from.*.> llm.v1"] = true
				}
				continue
			}
			if r.Interface == "llm-provider.v1" {
				sub[base+"."+s] = true
				continue
			}
			if r.Interface == "raw.v1" && collectorMethod(method) {
				sub[base+"._from.* raw.v1"] = true
				continue
			}
			if !reservedCollectorSubject(base) {
				sub[base+" "+name+"."+ver] = true
			}
			if addressed := base + "." + s; !reservedCollectorSubject(addressed) {
				sub[addressed] = true
			}
		}
	}
	if m.answersAssistant() {
		sub["rpc.assistant.v1.message._from.*."+s] = true
	}
	if m.CanListTools() {
		pub["rpc.core.v1.tools.list"] = true
	}
	if m.callsAssistant() {
		for _, p := range all {
			if p.Manifest.answersAssistant() {
				pub["rpc.assistant.v1.message._from."+s+"."+p.Name] = true
			}
		}
	}
	for _, op := range m.Uses.AI {
		for _, method := range op.llmMethods() {
			pub["rpc.llm.v1."+method+"._from."+s+"."+op.Op] = true
		}
	}
	for _, r := range m.Uses.RPC {
		if r.Interface == "core.v1" || r.Interface == "assistant.v1" {
			continue
		}
		if r.Interface == "llm.v1" || (r.Interface == "llm-provider.v1" && m.ID != "ai-router") {
			continue
		}
		if r.Interface == "raw.v1" && m.Kind == "collector" {
			// Never expand an omitted list to all methods of the provider.
			for _, method := range r.Methods {
				if collectorMethod(method) {
					pub[rpcSubject(r.Interface, method)+"._from."+s] = true
				}
			}
			continue
		}
		for _, method := range calledMethods(r, all) {
			if r.Interface == "raw.v1" && !m.mayCallRaw(method) {
				continue
			}
			base := rpcSubject(r.Interface, method)
			if reservedCollectorSubject(base) {
				continue
			}
			if r.Interface != "llm-provider.v1" {
				pub[base] = true
			}
			for _, p := range all {
				addressed := base + "." + p.Name
				if p.Manifest.providesMethod(r.Interface, method) && !reservedCollectorSubject(addressed) {
					pub[addressed] = true
				}
			}
		}
	}
	for _, t := range m.Provides.Events {
		pub[EventSubject(t, s)] = true
	}
	for _, t := range m.Uses.Events {
		st, c := StreamName(t), ConsumerName(s, t)
		pub["$JS.API.CONSUMER.MSG.NEXT."+st+"."+c] = true
		pub["$JS.API.CONSUMER.INFO."+st+"."+c] = true
		pub["$JS.ACK."+st+"."+c+".>"] = true
	}
	if m.Storage.Inbox {
		own := "OBJ_" + Bucket(s)
		for _, x := range []string{
			"$JS.API.STREAM.INFO." + own,
			"$JS.API.STREAM.MSG.GET." + own,
			"$JS.API.DIRECT.GET." + own,
			"$JS.API.DIRECT.GET." + own + ".>",
			"$JS.API.CONSUMER.CREATE." + own,
			"$JS.API.CONSUMER.CREATE." + own + ".>",
			"$JS.API.CONSUMER.DELETE." + own + ".>",
			"$JS.FC." + own + ".>",
		} {
			pub[x] = true
		}
	}
	for _, r := range Links(self, all) {
		pub["$O."+Bucket(r)+".>"] = true
		pub["$JS.API.STREAM.INFO.OBJ_"+Bucket(r)] = true
	}
	// Gatekeeper rights are derived from the manifest without uses.rpc: gate.v1.
	pub["rpc.gate.v1.keys"] = true
	switch m.Data.Access {
	case "pass":
		pub["rpc.gate.v1.pass.issue"] = true
		pub["rpc.gate.v1.places.list"] = true
	case "service":
		pub["rpc.gate.v1.pass.service"] = true
	}
	if m.IsChannel() {
		pub["rpc.gate.v1.places.list"] = true
	}
	if m.PressesButtons() {
		pub["rpc.gate.v1.pass.press"] = true
	}
	if m.IsDelivery() {
		pub["rpc.gate.v1.routes.list"] = true
	}
	return Permissions{Publish: sortedKeys(pub), Subscribe: sortedKeys(sub)}
}

// GatePermissions returns the exact bus permissions of the gatekeeper system container.
func GatePermissions(all []Instance) Permissions {
	pub := map[string]bool{
		"sys.gate.>":                          true,
		EventSubject("audit.pass.v1", "gate"): true,
		"rpc.core.v1.instances.list":          true,
	}
	for _, inst := range all {
		if inst.Manifest != nil && inst.Manifest.Data.Owner {
			pub["sys."+inst.Name+".canary"] = true
		}
	}
	sub := map[string]bool{
		"_INBOX.gate.>": true,
		"sys.gate.>":    true,
	}
	for _, method := range []string{
		"keys",
		"pass.issue",
		"pass.service",
		"pass.press",
		"places.list",
		"routes.list",
		"admin.sync-instances",
		"admin.spheres",
		"admin.service-get",
		"admin.service-set",
		"admin.instance-usage",
		"admin.status",
	} {
		subj := rpcSubject("gate.v1", method)
		sub[subj+" gate.v1"] = true
		sub[subj+".gate"] = true
	}
	return Permissions{Publish: sortedKeys(pub), Subscribe: sortedKeys(sub), AllowResponses: true}
}

// Links are the inbox owners self may put files to: a caller and the provider of
// an interface to each other, a publisher to those subscribed to its event.
func Links(self Instance, all []Instance) []string {
	out := map[string]bool{}
	for _, o := range all {
		if o.Name == self.Name || !o.Manifest.Storage.Inbox {
			continue
		}
		for _, r := range self.Manifest.Uses.RPC {
			if o.Manifest.providesInterface(r.Interface) {
				out[o.Name] = true
			}
		}
		for _, r := range o.Manifest.Uses.RPC {
			if self.Manifest.providesInterface(r.Interface) {
				out[o.Name] = true
			}
		}
		for _, t := range self.Manifest.Provides.Events {
			if o.Manifest.usesEvent(t) {
				out[o.Name] = true
			}
		}
	}
	return sortedKeys(out)
}

// EventTypes are the event types an instance publishes or listens to.
func (m *Manifest) EventTypes() []string {
	set := map[string]bool{}
	for _, t := range m.Provides.Events {
		set[t] = true
	}
	for _, t := range m.Uses.Events {
		set[t] = true
	}
	return sortedKeys(set)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Line is one right on the consent screen.
type Line struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Consent is the list of rights in human words, built from the same manifest
// fields the bus user is: what the operator agrees to is what they get.
func Consent(m *Manifest) []Line {
	var out []Line
	add := func(kind, format string, args ...any) { out = append(out, Line{kind, fmt.Sprintf(format, args...)}) }
	for _, r := range m.Provides.RPC {
		add("provides.rpc", "Отвечает на запросы %s: %s", r.Interface, strings.Join(r.Methods, ", "))
	}
	for _, t := range m.Provides.Events {
		add("provides.events", "Публикует события %s", t)
	}
	for _, r := range m.Uses.RPC {
		methods := "все методы"
		if len(r.Methods) > 0 {
			methods = strings.Join(r.Methods, ", ")
		}
		add("uses.rpc", "Зовёт %s: %s", r.Interface, methods)
		if r.Interface == "assistant.v1" && m.callsAssistant() {
			add("data", "Получает у вахтёра места канала и передаёт сообщения выбранному помощнику")
		}
		if r.Interface == "button.v1" && m.PressesButtons() {
			add("data", "Получает у вахтёра пропуск нажатия кнопки участником и передаёт его исполнителю")
		}
	}
	for _, t := range m.Uses.Events {
		add("uses.events", "Получает события %s", t)
	}
	for _, a := range m.Uses.AI {
		if a.SyncLLM() {
			add("uses.ai", "Передаёт данные модели через маршрутизатор для операции %s", a.Op)
		} else if a.JobLLM() {
			add("uses.ai", "Передаёт данные модели фоновым заданием через маршрутизатор для операции %s", a.Op)
		} else {
			add("uses.ai", "Просит ИИ (%s): операция %s", a.Kind, a.Op)
		}
	}
	for _, t := range m.Provides.Tools {
		add("provides.tools", "Даёт модели инструмент %s (%s)", t.Name, t.Kind)
	}
	if m.IsDelivery() {
		add("data", "Получает у вахтёра места, их участников и сферы для выбора маршрута")
	}
	switch m.Data.Access {
	case "pass":
		add("data", "Читает данные от имени человека — по пропуску вахтёра")
	case "service":
		add("data", "Читает данные без человека — служебным пропуском на сферы, которые выберет оператор")
	default:
		add("data", "Данные пользователя не читает")
	}
	if m.Data.Owner {
		add("data", "Хранит записи со сферами (участвует в проверке канарейкой)")
	}
	if contains(m.Network.Internet, "*") {
		add("network", "Выходит в интернет без ограничения адресов")
	} else if len(m.Network.Internet) > 0 {
		add("network", "Выходит в интернет; заявлено: %s. Адреса пока не ограничиваются", strings.Join(m.Network.Internet, ", "))
	} else {
		add("network", "В интернет не выходит")
	}
	if m.Storage.Database {
		add("storage", "Своя база данных")
	}
	if m.Storage.Volume {
		add("storage", "Свой том для файлов")
	}
	if m.Storage.Inbox {
		add("storage", "Получает файлы от связанных модулей")
	}
	if len(m.Secrets) > 0 {
		titles := make([]string, len(m.Secrets))
		for i, s := range m.Secrets {
			titles[i] = s.Title
		}
		add("secrets", "Просит секреты: %s", strings.Join(titles, ", "))
	}
	if m.UI != nil {
		add("ui", "Своя страница в ядре")
		for _, page := range m.UI.Pages {
			if page.Form {
				add("ui", "Принимает формы владельца (POST) на странице %s", page.Path)
			}
		}
	}
	return out
}

// RightsHash is the fingerprint of the consent lines.
func RightsHash(lines []Line) string {
	b, _ := json.Marshal(lines)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// RightsDiff describes how consent rights changed between two versions of a module.
type RightsDiff struct {
	Added     []Line `json:"added"`
	Removed   []Line `json:"removed"`
	Expanded  bool   `json:"expanded"`
	MajorBump bool   `json:"major_bump"`
	SameHash  bool   `json:"same_hash"`
}

// NeedsConsent reports whether updating from oldM to newM requires explicit operator consent.
func (d RightsDiff) NeedsConsent() bool {
	return d.Expanded || d.MajorBump
}

// DiffRights compares the consent lines and major versions of oldM and newM.
func DiffRights(oldM, newM *Manifest) RightsDiff {
	oldLines := Consent(oldM)
	newLines := Consent(newM)
	oldSet := make(map[Line]bool, len(oldLines))
	for _, l := range oldLines {
		oldSet[l] = true
	}
	newSet := make(map[Line]bool, len(newLines))
	for _, l := range newLines {
		newSet[l] = true
	}
	added := []Line{}
	for _, l := range newLines {
		if !oldSet[l] {
			added = append(added, l)
		}
	}
	removed := []Line{}
	for _, l := range oldLines {
		if !newSet[l] {
			removed = append(removed, l)
		}
	}
	oldMaj, err1 := MajorVersion(oldM.Version)
	newMaj, err2 := MajorVersion(newM.Version)
	majorBump := err1 == nil && err2 == nil && newMaj > oldMaj
	return RightsDiff{
		Added:     added,
		Removed:   removed,
		Expanded:  len(added) > 0,
		MajorBump: majorBump,
		SameHash:  RightsHash(oldLines) == RightsHash(newLines),
	}
}
