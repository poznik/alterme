package dlq

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func TestItemFromRawMsgOmitsBody(t *testing.T) {
	hdr := nats.Header{}
	hdr.Set("ce-id", "01ABC")
	hdr.Set("ce-type", "demo.created.v1")
	hdr.Set("ce-source", "alterme://demo")
	hdr.Set("ce-time", "2026-12-11T00:00:00Z")
	hdr.Set("ce-alterspheres", "work, family")
	hdr.Set("alter-dl-subject", "evt.demo.created.v1.demo")
	hdr.Set("alter-dl-stream", "DEMO_CREATED_V1")
	hdr.Set("alter-dl-seq", "42")
	hdr.Set("alter-dl-consumer", "probe--demo-created-v1")
	hdr.Set("alter-dl-deliveries", "5")
	hdr.Set("alter-dl-reason", "handler")
	hdr.Set("alter-dl-error", "RuntimeError")

	item := itemFromRawMsg(&nats.RawStreamMsg{
		Subject:  "evt.sys.dead-letter.v1.probe",
		Sequence: 7,
		Data:     []byte(`{"secret_user_text":"private content"}`),
		Header:   hdr,
		Time:     time.Unix(1_765_000_000, 0).UTC(),
	})
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private content") || strings.Contains(string(raw), "secret_user_text") {
		t.Fatalf("item leaked message body: %s", raw)
	}
	if item.Seq != 7 || item.Instance != "probe" || item.StreamSeq != 42 || item.Deliveries != 5 || len(item.Spheres) != 2 {
		t.Fatalf("unexpected item: %+v", item)
	}
}

func TestBuildDeadLetterAndRetryMsg(t *testing.T) {
	orig := nats.Header{}
	orig.Set("ce-id", "01ORIG")
	orig.Set("ce-source", "alterme://demo")
	orig.Set("ce-type", "demo.created.v1")
	orig.Set("Nats-Msg-Id", "01ORIG")

	dl := buildDeadLetterMsg("evt.demo.created.v1.demo", []byte(`{"id":"1"}`), orig, "probe", maxDeliveriesAdvisory{
		Stream: "DEMO_CREATED_V1", Consumer: "probe--demo-created-v1", StreamSeq: 9, Deliveries: 5,
	})
	if dl.Subject != "evt.sys.dead-letter.v1.probe" {
		t.Fatalf("dl subject = %q", dl.Subject)
	}
	if dl.Header.Get("Nats-Msg-Id") != "dl-01ORIG-probe--demo-created-v1" {
		t.Fatalf("dl msg id = %q", dl.Header.Get("Nats-Msg-Id"))
	}
	if dl.Header.Get("alter-dl-reason") != "max_deliveries" {
		t.Fatalf("dl reason = %q", dl.Header.Get("alter-dl-reason"))
	}

	repub, err := buildRetryMsg(dl.Subject, dl.Data, dl.Header, time.Unix(1_765_000_000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if repub.Subject != "evt.demo.created.v1.demo" {
		t.Fatalf("repub subject = %q", repub.Subject)
	}
	if repub.Header.Get("ce-id") != "01ORIG" || repub.Header.Get("ce-source") != "alterme://demo" {
		t.Fatalf("repub lost ce headers: %+v", repub.Header)
	}
	msgID := repub.Header.Get("Nats-Msg-Id")
	if len(msgID) != 26 || msgID == "01ORIG" {
		t.Fatalf("repub msg id = %q", msgID)
	}
	for i := 0; i < len(msgID); i++ {
		if !strings.ContainsRune(crockford, rune(msgID[i])) {
			t.Fatalf("repub msg id %q has non-ULID char %q", msgID, msgID[i])
		}
	}
	for k := range repub.Header {
		if strings.HasPrefix(strings.ToLower(k), "alter-dl-") {
			t.Fatalf("repub kept %s", k)
		}
	}
}
