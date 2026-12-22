package slotkernel

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadIdentityCapsule_PlaceholderRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2.1.353.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"_placeholder":true}`), 0o600))
	_, err := LoadIdentityCapsule(path)
	require.True(t, errors.Is(err, ErrCapsulePlaceholder), "got %v", err)
}

func TestLoadIdentityCapsule_ParsesRealCapsuleAndRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "capsule.json")
	raw := `{"version":"2.1.353","headers":{"user-agent":"claude-cli/2.1.353 (external, cli)","x-app":"cli"},"tls":{"profile":"claude-cli/2.1.353","alpn":["h2","http/1.1"],"h2":true},"fingerprint":"abc123"}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	c, err := LoadIdentityCapsule(path)
	require.NoError(t, err)
	require.Equal(t, "2.1.353", c.Version)
	require.Equal(t, "claude-cli/2.1.353 (external, cli)", c.Headers["user-agent"])
	require.Equal(t, "claude-cli/2.1.353", c.TLS.Profile)
	require.Equal(t, []string{"h2", "http/1.1"}, c.TLS.ALPN)
	require.True(t, c.TLS.H2)
	require.Equal(t, "abc123", c.Fingerprint)

	// 未知键拒绝
	require.NoError(t, os.WriteFile(path, []byte(`{"version":"2.1.353","surprise":true}`), 0o600))
	_, err = LoadIdentityCapsule(path)
	require.Error(t, err)

	// 缺 version 拒绝
	require.NoError(t, os.WriteFile(path, []byte(`{"headers":{}}`), 0o600))
	_, err = LoadIdentityCapsule(path)
	require.Error(t, err)

	// 空文件 / 缺失文件拒绝
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	_, err = LoadIdentityCapsule(path)
	require.Error(t, err)
	_, err = LoadIdentityCapsule(filepath.Join(dir, "absent.json"))
	require.Error(t, err)
}
