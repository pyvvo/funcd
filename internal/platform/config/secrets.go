package config

const (
	previousKeyFileKey = "secrets.previous.encryptionKeyFile"
	previousNoneKey    = "secrets.previous.none"
)

// CheckSecrets refuses a secrets.previous that describes no change of the Secrets key (ADR-0380 Decision 1). CheckBackup
// refuses the backups that a change from no key would fill with plaintext, and the keys themselves are checked once read.
func (c Config) CheckSecrets() []Finding {
	var f findings
	p := c.Secrets.Previous
	key := previousKeyFileKey
	if p.None {
		key = previousNoneKey
	}
	switch {
	case p.EncryptionKeyFile == "" && !p.None:
	case p.EncryptionKeyFile != "" && p.None:
		f.refuse(key, "%s and %s are both set: the server had a key before secrets.encryptionKeyFile, or it had none", previousKeyFileKey, previousNoneKey)
	case c.Secrets.EncryptionKeyFile == "":
		f.refuse(key, "%s is set without secrets.encryptionKeyFile, the key that Secret values move to", key)
	}
	return f.errs
}
