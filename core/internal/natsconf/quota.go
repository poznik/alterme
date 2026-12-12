package natsconf

import "strings"

// File reservations for new streams. Existing limits are owned by JetStream.
const (
	FileStoreBytes  = 10 << 30
	InboxBytes      = 256 << 20
	DeadLetterBytes = 256 << 20
	AuditBytes      = 256 << 20
)

// EventBytes returns the reservation per event type, shared by all instances.
func EventBytes(eventType string) int64 {
	switch {
	case strings.HasPrefix(eventType, "raw.record.v"):
		return 1 << 30
	case strings.HasPrefix(eventType, "audit."):
		return AuditBytes
	default:
		return 64 << 20
	}
}
