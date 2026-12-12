package manifest

import (
	"bytes"
	"slices"
	"testing"
)

func TestChatRights(t *testing.T) {
	const call = "uses: {rpc: [{interface: assistant.v1, methods: [message]}]}\n"
	const answer = "provides: {rpc: [{interface: assistant.v1, methods: [message]}]}\n"
	const list = "uses: {rpc: [{interface: core.v1, methods: [tools.list]}]}\n"
	parse := func(kind, extra string) (*Manifest, error) {
		return ParseYAML(bytes.Replace(demoYAML(extra), []byte("kind: other"), []byte("kind: "+kind), 1))
	}
	for _, invalid := range [][2]string{
		{"other", call}, {"other", answer}, {"other", list},
		{"assistant", call}, {"channel", answer}, {"channel", list},
		{"assistant", "provides: {rpc: [{interface: core.v1, methods: [tools.list]}]}"},
		{"assistant", "uses: {rpc: [{interface: core.v1, methods: [instances.list]}]}"},
		{"assistant", "uses: {rpc: [{interface: core.v1}]}"},
		{"channel", "uses: {rpc: [{interface: assistant.v1}]}"},
		{"channel", "uses: {rpc: [{interface: assistant.v1, methods: [message.other]}]}"},
	} {
		if _, err := parse(invalid[0], invalid[1]); err == nil {
			t.Errorf("accepted %v", invalid)
		}
	}
	ch, err := parse("channel", call)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := parse("assistant", answer+list)
	if err != nil {
		t.Fatal(err)
	}
	channel := Instance{"chat", ch}
	assistant := Instance{"helper", bot}
	other := Instance{"other", mustYAML(t, "other", "")}
	all := []Instance{channel, assistant, other}
	cp, ap := Rights(channel, all), Rights(assistant, all)
	if !ch.IsChannel() || !slices.Contains(cp.Publish, "rpc.gate.v1.places.list") ||
		!slices.Contains(cp.Publish, "rpc.assistant.v1.message._from.chat.helper") ||
		!slices.Contains(ap.Subscribe, "rpc.assistant.v1.message._from.*.helper") ||
		!slices.Contains(ap.Publish, "_INBOX.chat.>") || !slices.Contains(ap.Publish, "rpc.core.v1.tools.list") {
		t.Fatalf("channel %+v, assistant %+v", cp, ap)
	}
	for _, subject := range []string{
		"rpc.assistant.v1.message", "rpc.assistant.v1.message.helper",
		"rpc.assistant.v1.message._from.other.helper", "rpc.assistant.v1.message._from.chat.other",
		"rpc.core.v1.tools.list", "rpc.core.v1.instances.list",
	} {
		if slices.Contains(cp.Publish, subject) || slices.Contains(ap.Subscribe, subject) {
			t.Errorf("unexpected grant %s", subject)
		}
	}
	if slices.Contains(ap.Publish, "rpc.core.v1.instances.list") || slices.Contains(ap.Publish, "_INBOX.other.>") {
		t.Fatalf("unexpected assistant permissions %+v", ap)
	}
}
