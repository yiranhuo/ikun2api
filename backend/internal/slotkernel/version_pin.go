package slotkernel

import (
	"context"
	"encoding/json"
	"strings"
)

// VersionPin is the percent roll-out pin payload:
//
//	{"version":"2.1.353","percent":5}
type VersionPin struct {
	Version string `json:"version"`
	Percent int    `json:"percent"`
}

// PinnedVersionForAccount resolves the CLI version an account's CRAG turn
// should run: when a roll-out pin exists, the version differs from current and
// the account bucket (accountID % 100) is below percent, the pinned version is
// returned; otherwise current is returned unchanged.
func PinnedVersionForAccount(rawPin string, accountID int64, current string) string {
	rawPin = strings.TrimSpace(rawPin)
	if rawPin == "" || current == "" {
		return current
	}
	var pin VersionPin
	if err := json.Unmarshal([]byte(rawPin), &pin); err != nil {
		return current
	}
	if pin.Version == "" || pin.Version == current || pin.Percent <= 0 || pin.Percent > 100 {
		return current
	}
	bucket := accountID % 100
	if bucket < 0 {
		bucket += 100
	}
	if int(bucket) < pin.Percent {
		return pin.Version
	}
	return current
}

// VersionPinReader lets the slot kernel service supply the raw pin row to the
// CRAG request path without importing the service package.
type VersionPinReader func(ctx context.Context) string

// SetVersionPinReader installs the reader (wired by the service layer).
func (s *SlotKernelService) SetVersionPinReader(fn VersionPinReader) {
	if s == nil {
		return
	}
	s.versionPinMu.Lock()
	s.versionPinReader = fn
	s.versionPinMu.Unlock()
}

// VersionPinRaw returns the raw pin JSON, or "" when no reader is wired.
func (s *SlotKernelService) VersionPinRaw(ctx context.Context) string {
	if s == nil {
		return ""
	}
	s.versionPinMu.Lock()
	fn := s.versionPinReader
	s.versionPinMu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(ctx)
}

// PinnedVersionForAccount resolves the pin from the service reader.
func (s *SlotKernelService) PinnedVersionForAccount(ctx context.Context, accountID int64, current string) string {
	return PinnedVersionForAccount(s.VersionPinRaw(ctx), accountID, current)
}
