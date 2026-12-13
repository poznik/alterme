package manifest

import (
	"bytes"
	"slices"
	"testing"
)

func TestButtonAndRouteRights(t *testing.T) {
	parse := func(kind, extra string) *Manifest {
		t.Helper()
		m, err := ParseYAML(bytes.Replace(demoYAML(extra), []byte("kind: other"), []byte("kind: "+kind), 1))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	const ask = "uses: {rpc: [{interface: assistant.v1, methods: [message]}"
	plainChannel := Instance{"chat", parse("channel", ask+"]}\n")}
	pressChannel := Instance{"bot", parse("channel", ask+", {interface: button.v1, methods: [press]}]}\n")}
	executor := Instance{"notes", parse("storage", "provides: {rpc: [{interface: button.v1, methods: [press]}]}\n")}
	delivery := Instance{"delivery", parse("delivery", "")}
	all := []Instance{plainChannel, pressChannel, executor, delivery}

	plain, press, exec, route := Rights(plainChannel, all), Rights(pressChannel, all), Rights(executor, all), Rights(delivery, all)
	if slices.Contains(plain.Publish, "rpc.gate.v1.pass.press") || slices.Contains(plain.Publish, "rpc.gate.v1.routes.list") {
		t.Fatalf("channel without button.v1 got press rights: %v", plain.Publish)
	}
	for _, s := range []string{"rpc.gate.v1.pass.press", "rpc.button.v1.press.notes"} {
		if !slices.Contains(press.Publish, s) {
			t.Errorf("button channel lacks %s", s)
		}
	}
	if slices.Contains(press.Publish, "rpc.gate.v1.routes.list") {
		t.Error("channel got routes.list")
	}
	if !slices.Contains(exec.Subscribe, "rpc.button.v1.press.notes") || !slices.Contains(exec.Publish, "_INBOX.bot.>") {
		t.Fatalf("executor rights %+v", exec)
	}
	if slices.Contains(exec.Publish, "rpc.gate.v1.pass.press") || slices.Contains(exec.Publish, "rpc.gate.v1.routes.list") {
		t.Fatalf("executor got gate rights %v", exec.Publish)
	}
	if !slices.Contains(route.Publish, "rpc.gate.v1.routes.list") || slices.Contains(route.Publish, "rpc.gate.v1.pass.press") {
		t.Fatalf("delivery rights %v", route.Publish)
	}
	if !delivery.Manifest.IsDelivery() || pressChannel.Manifest.IsDelivery() || !pressChannel.Manifest.PressesButtons() || plainChannel.Manifest.PressesButtons() {
		t.Fatal("module kind helpers")
	}
	gate := GatePermissions(all)
	for _, s := range []string{"rpc.gate.v1.pass.press gate.v1", "rpc.gate.v1.routes.list.gate"} {
		if !slices.Contains(gate.Subscribe, s) {
			t.Errorf("gatekeeper does not serve %s", s)
		}
	}
	hasLine := func(m *Manifest, text string) bool {
		for _, l := range Consent(m) {
			if l.Text == text {
				return true
			}
		}
		return false
	}
	if !hasLine(pressChannel.Manifest, "Получает у вахтёра пропуск нажатия кнопки участником и передаёт его исполнителю") ||
		hasLine(plainChannel.Manifest, "Получает у вахтёра пропуск нажатия кнопки участником и передаёт его исполнителю") ||
		!hasLine(delivery.Manifest, "Получает у вахтёра места, их участников и сферы для выбора маршрута") {
		t.Fatal("consent lines do not match the granted gatekeeper rights")
	}
}
