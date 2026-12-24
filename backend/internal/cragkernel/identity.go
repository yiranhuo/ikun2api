package cragkernel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// claudeIdentity is the per-account device identity that the native CC CLI
// would otherwise mint fresh for every turn directory.
//
// CC 2.1.353 stores its identity in $CLAUDE_CONFIG_DIR/.claude.json as 64-hex
// userID / machineID and sends userID verbatim as metadata.user_id.device_id on
// every upstream request. The CRAG kernel runs every turn in a fresh
// <base>/acct-<N>/turn-<uuid>/ directory, so without seeding that file each
// turn would present a brand-new device to upstream (observed in 43 captures:
// same session_id, different device_id on consecutive turns). One upstream
// account must look like one stable machine, so the identity is generated once
// per account, persisted under <base>/acct-<N>/identity.json and copied into
// each turn's .claude.json before the CLI starts.
type claudeIdentity struct {
	UserID            string `json:"userID"`
	MachineID         string `json:"machineID"`
	FirstStartTime    string `json:"firstStartTime"`
	FirstStartVersion string `json:"firstStartVersion"`
	MigrationVersion  int    `json:"migrationVersion"`
}

// claudeJSONSeed is the subset of ~/.claude.json the CLI needs to adopt a
// pre-existing identity. Everything else (pluginUsage, caches, ...) CC fills in
// itself during the turn.
type claudeJSONSeed struct {
	UserID            string `json:"userID"`
	MachineID         string `json:"machineID"`
	FirstStartTime    string `json:"firstStartTime"`
	FirstStartVersion string `json:"firstStartVersion"`
	MigrationVersion  int    `json:"migrationVersion"`
}

func newClaudeIdentity(version string) (*claudeIdentity, error) {
	userID, err := randomHex32()
	if err != nil {
		return nil, err
	}
	machineID, err := randomHex32()
	if err != nil {
		return nil, err
	}
	if version == "" {
		version = "2.1.353"
	}
	return &claudeIdentity{
		UserID:            userID,
		MachineID:         machineID,
		FirstStartTime:    time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		FirstStartVersion: version,
		MigrationVersion:  15,
	}, nil
}

func randomHex32() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func validHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

func (k *Kernel) identityPath(accountID int64) string {
	return filepath.Join(k.baseDir, fmt.Sprintf("acct-%d", accountID), "identity.json")
}

// loadOrCreateIdentity returns the stable identity for one upstream account,
// creating and persisting it on first use.
func (k *Kernel) loadOrCreateIdentity(accountID int64, version string) (*claudeIdentity, error) {
	k.identityMu.Lock()
	defer k.identityMu.Unlock()
	if k.identities == nil {
		k.identities = map[int64]*claudeIdentity{}
	}
	if id, ok := k.identities[accountID]; ok {
		return id, nil
	}
	path := k.identityPath(accountID)
	if raw, err := os.ReadFile(path); err == nil {
		var id claudeIdentity
		if jerr := json.Unmarshal(raw, &id); jerr == nil && validHex64(id.UserID) && validHex64(id.MachineID) {
			k.identities[accountID] = &id
			return &id, nil
		}
		// Corrupt identity file: keep going with a fresh identity rather than
		// pinning an invalid one. The file is overwritten below.
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	id, err := newClaudeIdentity(version)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	if err := atomicWriteFile(path, raw, 0o600); err != nil {
		return nil, err
	}
	k.identities[accountID] = id
	return id, nil
}

// seedClaudeIdentity writes the account identity into the turn's
// $CLAUDE_CONFIG_DIR/.claude.json before the CLI starts. The turn dir is fresh
// every turn, so this never races with a running CLI.
func threadIdentityIntoClaudeConfig(turnDir string, id *claudeIdentity) error {
	if id == nil {
		return errors.New("cragkernel: nil claude identity")
	}
	cfgDir := filepath.Join(turnDir, "claude-config")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return err
	}
	seed := claudeJSONSeed{
		UserID:            id.UserID,
		MachineID:         id.MachineID,
		FirstStartTime:    id.FirstStartTime,
		FirstStartVersion: id.FirstStartVersion,
		MigrationVersion:  id.MigrationVersion,
	}
	raw, err := json.Marshal(seed)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(cfgDir, ".claude.json"), raw, 0o600)
}
