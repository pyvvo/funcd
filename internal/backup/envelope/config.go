package envelope

import (
	"log/slog"
	"os"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/blob/s3gateway"
	"github.com/pyvvo/funcd/internal/platform/config"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
)

// LoadMaster migrates a working-directory master and loads the node master secret from its place, gateway on or off
// (Decision 7). The daemon and funcd upgrade (ADR-0207) load it alike.
func LoadMaster(cfg config.Config, log *slog.Logger) ([]byte, error) {
	file, dataDir := cfg.S3Gateway.MasterSecretFile, cfg.Storage.DataDir
	if err := s3gateway.MigrateMaster(file, dataDir, cfg.S3Gateway.Enabled, log); err != nil {
		return nil, err
	}
	return s3gateway.LoadOrCreateMaster(file, dataDir)
}

// ReadSecretsKeys reads secrets.encryptionKeyFile and secrets.previous, the zero Keys when neither is set. A file that
// does not hold a key, or keys that describe no change of it (ADR-0380 Decision 1), are fault.Invalid naming the config
// key, never the key.
func ReadSecretsKeys(cfg config.Config) (aesgcm.Keys, error) {
	const op = "envelope.ReadSecretsKeys"
	keys := aesgcm.Keys{PreviousNone: cfg.Secrets.Previous.None}
	for _, f := range []struct {
		key, path string
		dst       *[]byte
	}{
		{"secrets.encryptionKeyFile", cfg.Secrets.EncryptionKeyFile, &keys.Current},
		{"secrets.previous.encryptionKeyFile", cfg.Secrets.Previous.EncryptionKeyFile, &keys.Previous},
	} {
		if f.path == "" {
			continue
		}
		key, err := os.ReadFile(f.path)
		if err != nil {
			return aesgcm.Keys{}, fault.Wrapf(err, fault.Invalid, op, "read %s %s", f.key, f.path)
		}
		if err := (aesgcm.Keys{Current: key}).Check(op); err != nil {
			return aesgcm.Keys{}, fault.Wrapf(err, fault.Invalid, op, "%s %s", f.key, f.path)
		}
		*f.dst = key
	}
	if err := keys.Check(op); err != nil {
		return aesgcm.Keys{}, fault.Wrapf(err, fault.Invalid, op, "secrets.encryptionKeyFile and secrets.previous")
	}
	return keys, nil
}

// FromConfig applies Decision 2's start rules when backup.target is set: a violation is refused, and the keys'
// fingerprints are logged. nil without a target. pending is Config.Pending: nil for a generation that no serving funcd
// writes, which names the previous Secrets key whenever one is configured.
func FromConfig(cfg config.Config, master []byte, pending func() bool, log *slog.Logger) (*Sealer, error) {
	if cfg.Backup.Target == "" {
		return nil, nil
	}
	keys, err := ReadSecretsKeys(cfg)
	if err != nil {
		return nil, err
	}
	return New(Config{
		Recipients:  cfg.Backup.Encryption.Recipients,
		None:        cfg.Backup.Encryption.None,
		SecretsKeys: keys,
		Pending:     pending,
		Master:      master,
		Logger:      log,
	})
}
