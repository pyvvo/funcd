package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"syscall"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/platform/config"
	"github.com/pyvvo/funcd/pkg/funcd"
)

// maxTokenFileBytes bounds a token file read (ADR-0171 Decision 2).
const maxTokenFileBytes = 4096

// builtInTokenWayOut is what a start refused for the built-in dev token can set (ADR-0314 Decision 2).
const builtInTokenWayOut = "set auth.credentials, or auth.token (FUNCD_TOKEN) to a token of your own, or use a loopback address"

// credentialOption maps auth.* to the credential option (ADR-0171): auth.credentials ⇒ WithCredentials, else the
// auth.token shorthand ⇒ WithDevAuth. It reads every token file and checks every entry, so buildOptions calls it
// before it opens Badger, the substrate or KV. Errors name keys, paths and indexes, never a token.
func credentialOption(cfg config.Config, log *slog.Logger) (funcd.Option, error) {
	const op = "credentialOption"
	if cfg.Auth.Credentials == nil {
		return devAuthOption(cfg, log)
	}
	creds := make([]funcd.Credential, 0, len(cfg.Auth.Credentials))
	first := make(map[string]int, len(cfg.Auth.Credentials))
	perRole := map[string]int{}
	for i, e := range cfg.Auth.Credentials {
		key := fmt.Sprintf("auth.credentials[%d]", i)
		nss := e.Namespaces
		var err error
		switch {
		case e.Role == "admin" && nss != nil:
			return nil, fault.Invalidf(op, "config key %q is set on an admin, which spans every namespace: remove it", key+".namespaces")
		case e.Role != "admin" && nss == nil:
			nss = []string{"default"}
		case e.Role != "admin":
			if nss, err = namespaceList(key+".namespaces", nss); err != nil {
				return nil, err
			}
		}
		token, err := readTokenFile(key+".tokenFile", e.TokenFile)
		if err != nil {
			return nil, err
		}
		if token == funcd.DevToken {
			return nil, fault.Invalidf(op, "config key %q: token file %q holds the built-in dev token: generate a new one", key+".tokenFile", e.TokenFile)
		}
		if token == funcd.DevAdminToken {
			return nil, fault.Invalidf(op, "config key %q: token file %q holds the built-in dev admin token: generate a new one", key+".tokenFile", e.TokenFile)
		}
		if j, dup := first[token]; dup {
			return nil, fault.Invalidf(op, "config keys %q and %q hold the same token", fmt.Sprintf("auth.credentials[%d]", j), key)
		}
		first[token] = i
		perRole[e.Role]++
		creds = append(creds, funcd.Credential{Token: token, Role: e.Role, Namespaces: nss})
	}
	log.Info("funcd: static credentials loaded",
		"admin", perRole["admin"], "developer", perRole["developer"], "viewer", perRole["viewer"])
	return funcd.WithCredentials(creds...), nil
}

// devAuthOption maps the auth.token shorthand to WithDevAuth, holding its token and namespaces to the token-file
// rules so a value no request can use refuses startup (#717).
func devAuthOption(cfg config.Config, log *slog.Logger) (funcd.Option, error) {
	const op = "devAuthOption"
	if builtInTokenInEffect(cfg) {
		log.Warn("funcd: using the built-in dev token, which works only on loopback: to reach funcd from another machine, " +
			"set server.listenAddr and auth.credentials")
	}
	token := funcd.DevToken
	if cfg.Auth.Token != "" {
		t, err := parseToken(cfg.Auth.Token)
		if err != nil {
			return nil, fault.Invalidf(op, "config key %q %v", "auth.token (FUNCD_TOKEN)", err)
		}
		if t == funcd.DevAdminToken {
			return nil, fault.Invalidf(op, "config key %q holds the built-in dev admin token, which only funcdctl dev answers: "+
				"set a token of your own", "auth.token (FUNCD_TOKEN)")
		}
		token = t
	}
	nss, err := namespaceList("auth.namespaces (FUNCD_AUTH_NAMESPACES)", cfg.Auth.Namespaces)
	if err != nil {
		return nil, err
	}
	return funcd.WithDevAuth(token, nss...), nil
}

// builtInTokenInEffect reports whether cfg makes funcd.DevToken the daemon's credential: auth.credentials is absent and
// auth.token is empty or, trimmed as devAuthOption trims it, equals it (ADR-0314 Decision 2).
func builtInTokenInEffect(cfg config.Config) bool {
	if cfg.Auth.Credentials != nil {
		return false
	}
	if cfg.Auth.Token == "" {
		return true
	}
	token, err := parseToken(cfg.Auth.Token)
	return err == nil && token == funcd.DevToken
}

// checkBuiltInTokenBind refuses the built-in dev token on an address off loopback: the control plane's, and the data
// plane's when the edge reads the same credentials (ADR-0314 Decisions 2 and 6). Its errors name the key, never a token.
func checkBuiltInTokenBind(cfg config.Config) error {
	const op = "checkBuiltInTokenBind"
	if !builtInTokenInEffect(cfg) {
		return nil
	}
	if addr := cfg.Server.ListenAddr; !config.IsLoopbackAddr(addr) {
		return fault.Invalidf(op, "config key %q is %q, off loopback, and the built-in dev token works only on loopback: %s",
			"server.listenAddr (FUNCD_LISTEN_ADDR)", addr, builtInTokenWayOut)
	}
	if addr := cfg.Server.DataPlaneAddr; cfg.Server.Auth.Edge && !config.IsLoopbackAddr(addr) {
		return fault.Invalidf(op, "config key %q is %q, off loopback, server.auth.edge is on, and the built-in dev token works only on loopback: %s",
			"server.dataPlaneAddr (FUNCD_DATA_PLANE_ADDR)", addr, builtInTokenWayOut)
	}
	return nil
}

// namespaceList returns the namespaces at key with surrounding whitespace trimmed, refusing an empty list or entry.
func namespaceList(key string, nss []string) ([]string, error) {
	const op = "namespaceList"
	if len(nss) == 0 {
		return nil, fault.Invalidf(op, "config key %q is empty: omit it for default", key)
	}
	out := make([]string, len(nss))
	for i, n := range nss {
		if out[i] = strings.TrimSpace(n); out[i] == "" {
			return nil, fault.Invalidf(op, "config key %q has an empty entry at index %d: remove it", key, i)
		}
	}
	return out, nil
}

// readTokenFile opens path read-only and non-blocking (a FIFO never stalls startup), checks the opened file, and
// reads its one token (ADR-0171 Decision 2).
func readTokenFile(key, path string) (string, error) {
	const op = "readTokenFile"
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // operator-supplied token file
	if err != nil {
		return "", fault.Invalidf(op, "config key %q: open token file: %v", key, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", fault.Invalidf(op, "config key %q: stat token file: %v", key, err)
	}
	if err := checkTokenFile(fi, os.Geteuid()); err != nil {
		return "", fault.Invalidf(op, "config key %q: token file %q %v", key, path, err)
	}
	token, err := readToken(f)
	if err != nil {
		return "", fault.Invalidf(op, "config key %q: token file %q %v", key, path, err)
	}
	return token, nil
}

// readToken reads at most maxTokenFileBytes and returns its one token (parseToken).
func readToken(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxTokenFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("could not be read: %w", err)
	}
	if len(b) > maxTokenFileBytes {
		return "", fmt.Errorf("is larger than %d bytes", maxTokenFileBytes)
	}
	return parseToken(string(b))
}

// parseToken returns the one token in s, ASCII whitespace trimmed.
func parseToken(s string) (string, error) {
	token := strings.Trim(s, " \t\n\v\f\r")
	if token == "" {
		return "", errors.New("holds no token (empty or whitespace only)")
	}
	for i := range len(token) {
		if c := token[i]; c < 0x21 || c > 0x7e {
			return "", errors.New("must hold one token of printable ASCII (0x21-0x7E) on one line")
		}
	}
	return token, nil
}

// checkTokenFile refuses a token file that is not regular, that a group or other can access, or that neither the
// daemon's effective UID nor root owns.
func checkTokenFile(fi os.FileInfo, euid int) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("is not a regular file (%s)", fi.Mode().Type())
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("has mode %#o, open to group or others: chmod 0600 (or 0400); "+
			"a Kubernetes secret volume needs defaultMode: 0400, a Docker secret mode=0400 with uid=%d", perm, euid)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("has no owner information")
	}
	if uid := int(st.Uid); uid != euid && uid != 0 {
		return fmt.Errorf("is owned by uid %d, not the daemon's uid %d or root", uid, euid)
	}
	return nil
}

// secretFile is one set key of ADR-0326 Decision 1 and the path it names.
type secretFile struct{ key, path string }

// secretFiles returns the set keys of ADR-0326 Decision 1, the secret files other than token files, in its order.
func secretFiles(cfg config.Config) []secretFile {
	all := []secretFile{
		{"secrets.encryptionKeyFile", cfg.Secrets.EncryptionKeyFile},
		{"secrets.previous.encryptionKeyFile", cfg.Secrets.Previous.EncryptionKeyFile},
		{"backup.credentialsFile", cfg.Backup.CredentialsFile},
		{"blob.credentialsFile", cfg.Blob.CredentialsFile},
		{"kvstore.backup.credentialsFile", cfg.Kvstore.Backup.CredentialsFile},
		{"s3gateway.masterSecretFile", cfg.S3Gateway.MasterSecretFile},
		{"server.tls.keyFile", cfg.Server.TLS.KeyFile},
	}
	set := all[:0]
	for _, f := range all {
		if f.path != "" {
			set = append(set, f)
		}
	}
	return set
}

// warnExposedSecretFiles logs one warning per file of secretFiles that checkTokenFile refuses for euid, and never fails:
// the start goes on (ADR-0326 Decisions 2 and 3). A path that does not stat is left to its loader.
func warnExposedSecretFiles(cfg config.Config, euid int, log *slog.Logger) {
	for _, f := range secretFiles(cfg) {
		fi, err := os.Stat(f.path)
		if err != nil {
			continue
		}
		if err := checkTokenFile(fi, euid); err != nil {
			log.Warn("funcd: secret file open to other users", "key", f.key, "path", f.path, "problem", err.Error())
		}
	}
}
