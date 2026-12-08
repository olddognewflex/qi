package service

import (
	"time"

	"qi/internal/vault"
)

type CaptureService struct {
	InboxPath string
}

// NewCaptureService builds a CaptureService writing captures into inboxPath.
func NewCaptureService(inboxPath string) CaptureService {
	return CaptureService{InboxPath: inboxPath}
}

func (s CaptureService) Capture(text string) error {
	_, err := vault.WriteCapture(s.InboxPath, text)
	return err
}

// CaptureAt writes a capture stamped with an explicit capture time (see
// vault.WriteCaptureAt). The `qi capture` hot path keeps using Capture.
func (s CaptureService) CaptureAt(text string, at time.Time) error {
	_, err := vault.WriteCaptureAt(s.InboxPath, text, at)
	return err
}
