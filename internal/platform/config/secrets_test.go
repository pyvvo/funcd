package config_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/platform/config"
)

// ADR-0380 Decision 1, a row per rule: secrets.previous names the key that secrets.encryptionKeyFile replaces, or that
// there was none. Alone, or both at once, it describes no change; and no backup leaves unsealed while the values that it
// would carry may be in plaintext.
func TestSecretsPreviousRules(t *testing.T) {
	t.Parallel()
	const k1, k2 = "/etc/funcd/secrets-1.key", "/etc/funcd/secrets-2.key"
	for name, tc := range map[string]struct {
		set    func(c *config.Config)
		refuse string
	}{
		"a key alone":               {set: func(c *config.Config) { c.Secrets.EncryptionKeyFile = k2 }},
		"another key":               {set: func(c *config.Config) { c.Secrets.EncryptionKeyFile, c.Secrets.Previous.EncryptionKeyFile = k2, k1 }},
		"the first key":             {set: func(c *config.Config) { c.Secrets.EncryptionKeyFile, c.Secrets.Previous.None = k2, true }},
		"a previous key alone":      {set: func(c *config.Config) { c.Secrets.Previous.EncryptionKeyFile = k1 }, refuse: "secrets.previous.encryptionKeyFile"},
		"none before, and none now": {set: func(c *config.Config) { c.Secrets.Previous.None = true }, refuse: "secrets.previous.none"},
		"a previous key and none": {set: func(c *config.Config) {
			c.Secrets.EncryptionKeyFile, c.Secrets.Previous.EncryptionKeyFile, c.Secrets.Previous.None = k2, k1, true
		}, refuse: "secrets.previous.none"},
		"another key, unsealed backups": {set: func(c *config.Config) {
			c.Secrets.EncryptionKeyFile, c.Secrets.Previous.EncryptionKeyFile = k2, k1
			c.Backup.Target, c.Backup.Encryption.None, c.Kvstore.Backup.Enabled = "file:///srv/backup", true, true
		}},
		"the first key, an unsealed platform backup": {set: func(c *config.Config) {
			c.Secrets.EncryptionKeyFile, c.Secrets.Previous.None = k2, true
			c.Backup.Target, c.Backup.Encryption.None = "file:///srv/backup", true
		}, refuse: "backup.encryption.none"},
		"the first key, an unsealed KV backup": {set: func(c *config.Config) {
			c.Secrets.EncryptionKeyFile, c.Secrets.Previous.None = k2, true
			c.Kvstore.Backup.Enabled, c.Kvstore.Backup.Target, c.Kvstore.Backup.Encryption.None = true, "file:///srv/kv", true
		}, refuse: "kvstore.backup.encryption.none"},
		"the first key, sealed backups": {set: func(c *config.Config) {
			c.Secrets.EncryptionKeyFile, c.Secrets.Previous.None = k2, true
			c.Backup.Target, c.Backup.Encryption.Recipients, c.Kvstore.Backup.Enabled = "file:///srv/backup", []string{"/r"}, true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, err := config.Load("", config.Flags{})
			require.NoError(t, err)
			tc.set(&c)
			err = c.Validate()
			if tc.refuse == "" {
				require.NoError(t, err)
				return
			}
			require.Equal(t, fault.Invalid, fault.KindOf(err), "%v", err)
			require.ErrorContains(t, err, tc.refuse)
		})
	}
}
