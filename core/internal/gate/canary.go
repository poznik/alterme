package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	canaryStartupDelay = 10 * time.Minute
	canaryInterval     = 24 * time.Hour
	canaryTimeout      = 10 * time.Second
	healthInterval     = 30 * time.Second
)

// RunCanary executes a live canary pass across every sphere and every running
// data owner, updates the cached summary and publishes sys.gate.health.
func (s *Service) RunCanary(ctx context.Context) CanarySummary {
	now := s.now().UTC()
	owners, err := s.store.OwnersRunning(ctx)
	if err != nil {
		s.logger.Warn("canary load owners", "err", err)
		return s.canarySummary()
	}
	if len(owners) == 0 {
		sum := CanarySummary{
			Status:  "idle",
			At:      now.Format(time.RFC3339),
			Message: "нечего проверять",
		}
		s.setCanarySummary(sum)
		s.PublishHealth(ctx)
		return sum
	}
	spheres, err := s.store.Spheres(ctx)
	if err != nil {
		s.logger.Warn("canary load spheres", "err", err)
		return s.canarySummary()
	}
	nc := s.conn()
	if nc == nil || !nc.IsConnected() {
		sum := CanarySummary{
			Status:  "silent",
			At:      now.Format(time.RFC3339),
			Message: "шина недоступна",
		}
		s.setCanarySummary(sum)
		return sum
	}

	sphereIDs := make([]string, len(spheres))
	for i, sp := range spheres {
		sphereIDs[i] = sp.ID
	}

	overall := "ok"
	var notes []string
	results := make([]CanaryOwnerResult, 0, len(owners))

	for _, owner := range owners {
		res := s.checkOwnerCanary(ctx, nc, owner, sphereIDs)
		results = append(results, res)
		switch res.Status {
		case "leak":
			overall = "leak"
			notes = append(notes, owner+": "+res.Message)
		case "silent":
			if overall != "leak" {
				overall = "silent"
			}
			notes = append(notes, owner+": "+res.Message)
		}
	}

	msg := "утечек не обнаружено"
	if len(notes) > 0 {
		msg = strings.Join(notes, "; ")
	}
	sum := CanarySummary{
		Status:  overall,
		At:      now.Format(time.RFC3339),
		Message: msg,
		Owners:  results,
	}
	s.setCanarySummary(sum)
	s.PublishHealth(ctx)
	return sum
}

func (s *Service) checkOwnerCanary(ctx context.Context, nc *nats.Conn, owner string, spheres []string) CanaryOwnerResult {
	for _, sp := range spheres {
		var foreign []string
		for _, other := range spheres {
			if other != sp {
				foreign = append(foreign, other)
			}
		}
		if foreign == nil {
			foreign = []string{}
		}
		jwtTok, _, err := s.IssueCanaryPass(ctx, sp, CanaryTTL)
		if err != nil {
			return CanaryOwnerResult{Instance: owner, Status: "silent", Message: err.Error()}
		}
		payload, _ := json.Marshal(struct {
			Pass    string   `json:"pass"`
			Foreign []string `json:"foreign"`
		}{
			Pass:    jwtTok,
			Foreign: foreign,
		})
		now := s.now().UTC()
		msg := nats.NewMsg("sys." + owner + ".canary")
		msg.Data = payload
		msg.Header.Set("ce-specversion", "1.0")
		msg.Header.Set("ce-id", NewULID(now))
		msg.Header.Set("ce-source", "alterme://gate")
		msg.Header.Set("ce-type", "sys.canary.v1")
		msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
		msg.Header.Set("content-type", "application/json")
		msg.Header.Set("traceparent", NewTraceparent())

		cctx, cancel := context.WithTimeout(ctx, canaryTimeout)
		reply, err := nc.RequestMsgWithContext(cctx, msg)
		cancel()
		if err != nil {
			return CanaryOwnerResult{Instance: owner, Status: "silent", Message: "нет ответа от канарейки"}
		}
		if st := reply.Header.Get("alter-status"); st != "" && st != "ok" {
			return CanaryOwnerResult{Instance: owner, Status: "silent", Message: "ответ " + st}
		}
		var body struct {
			Released [][]string `json:"released"`
		}
		if err := json.Unmarshal(reply.Data, &body); err != nil {
			return CanaryOwnerResult{Instance: owner, Status: "silent", Message: "некорректный ответ канарейки"}
		}
		for _, recSpheres := range body.Released {
			if len(recSpheres) == 0 {
				return CanaryOwnerResult{Instance: owner, Status: "leak", Message: "отдана запись без сфер при пропуске " + sp}
			}
			for _, rs := range recSpheres {
				if !slices.Contains([]string{sp}, rs) {
					return CanaryOwnerResult{Instance: owner, Status: "leak", Message: fmt.Sprintf("отдана сфера %s при пропуске %s", rs, sp)}
				}
			}
		}
	}
	return CanaryOwnerResult{Instance: owner, Status: "ok"}
}

// RunCanaryLoop runs the live canary 10 minutes after startup and then every 24h.
func (s *Service) RunCanaryLoop(ctx context.Context) {
	first := time.NewTimer(canaryStartupDelay)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	s.RunCanary(ctx)

	tick := time.NewTicker(canaryInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.RunCanary(ctx)
		}
	}
}

// PublishHealth sends a manifest-shaped heartbeat on sys.gate.health.
func (s *Service) PublishHealth(ctx context.Context) {
	nc := s.conn()
	if nc == nil || !nc.IsConnected() {
		return
	}
	keysStatus := "ok"
	keysMsg := ""
	if _, err := s.store.SigningKey(ctx); err != nil {
		keysStatus = "failing"
		keysMsg = "нет действующего ключа подписи"
	}

	c := s.canarySummary()
	canaryCheckStatus := "ok"
	switch c.Status {
	case "leak":
		canaryCheckStatus = "failing"
	case "silent":
		canaryCheckStatus = "degraded"
	}
	canaryMsg := c.Message
	if canaryMsg == "" {
		canaryMsg = "нечего проверять"
	}

	overall := "ok"
	msg := ""
	if keysStatus == "failing" || canaryCheckStatus == "failing" {
		overall = "failing"
		if keysMsg != "" {
			msg = keysMsg
		} else {
			msg = canaryMsg
		}
	} else if canaryCheckStatus == "degraded" {
		overall = "degraded"
		msg = canaryMsg
	}

	body, _ := json.Marshal(struct {
		Status  string `json:"status"`
		Message string `json:"message,omitempty"`
		Checks  []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Message string `json:"message,omitempty"`
		} `json:"checks"`
	}{
		Status:  overall,
		Message: msg,
		Checks: []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Message string `json:"message,omitempty"`
		}{
			{Name: "keys", Status: keysStatus, Message: keysMsg},
			{Name: "canary", Status: canaryCheckStatus, Message: canaryMsg},
		},
	})
	_ = nc.Publish("sys.gate.health", body)
}

// RunHealthLoop publishes sys.gate.health on startup and every 30 seconds.
func (s *Service) RunHealthLoop(ctx context.Context) {
	s.PublishHealth(ctx)
	tick := time.NewTicker(healthInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.PublishHealth(ctx)
		}
	}
}
