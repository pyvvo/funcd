package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/store"
)

// backchannelLogoutPath is where providers send their logout tokens (ADR-0377 Decision 1).
const backchannelLogoutPath = v1.AuthPath + "/backchannel-logout"

// A delivery's body is at most maxLogoutBodyBytes, and its token's iat at most logoutTokenMaxAge away from now, past or
// future (ADR-0377 Decisions 1 and 2).
const (
	maxLogoutBodyBytes = 64 << 10
	logoutTokenMaxAge  = 2 * time.Minute
)

// backchannelLogoutEvent is the events member a logout token carries (Back-Channel Logout 1.0 §2.4).
const backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// logoutClaims are what the edge reads of a logout token; nonce is read only to refuse it.
type logoutClaims struct {
	Issuer   string                     `json:"iss"`
	Audience audience                   `json:"aud"`
	IssuedAt *float64                   `json:"iat"`
	Expiry   *float64                   `json:"exp"`
	JTI      string                     `json:"jti"`
	Events   map[string]json.RawMessage `json:"events"`
	Subject  string                     `json:"sub"`
	SID      string                     `json:"sid"`
	Nonce    json.RawMessage            `json:"nonce"`
}

// backchannelLogout answers a provider's logout token (ADR-0377 Decisions 1 to 3): 200 once the revocation is applied
// and, with a revocations Function, kept; 400 for a token that fails the checks; 403 for a caller pinned to another
// namespace; 503 when the provider cannot be read or the record cannot be kept.
func (g *Gate) backchannelLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, maxLogoutBodyBytes)
	if err := r.ParseForm(); err != nil {
		invalidLogout(w, fmt.Sprintf("the body is not a form of at most %d bytes", maxLogoutBodyBytes))
		return
	}
	raw := r.PostForm.Get("logout_token")
	if raw == "" {
		invalidLogout(w, "a POST carries no logout_token")
		return
	}
	payload, err := tokenPayload(raw)
	var c logoutClaims
	if err != nil || json.Unmarshal(payload, &c) != nil {
		invalidLogout(w, "the logout token is not a JWT")
		return
	}
	pinned, _ := ctx.Value(callerKey{}).(v1.NamespaceName)
	views, foreign, err := g.candidates(ctx, c.Issuer, c.Audience, pinned)
	switch {
	case err != nil && len(views) == 0:
		g.log.WarnContext(ctx, "edge back-channel logout: a provider cannot be read", "issuer", c.Issuer, "error", err)
		fault.WriteProblem(w, fault.Unavailablef(op, "the logout token's provider cannot be read"))
		return
	case len(views) == 0 && foreign:
		fault.WriteProblem(w, fault.Forbiddenf(op, "outside the caller's namespace"))
		return
	case len(views) == 0:
		invalidLogout(w, "the logout token names no client funcd knows of its issuer")
		return
	}
	if err := g.checkSignature(ctx, views, raw); err != nil {
		invalidLogout(w, err.Error())
		return
	}
	now := g.clock.Now()
	if err := checkLogoutClaims(c, now); err != nil {
		invalidLogout(w, err.Error())
		return
	}
	rec := revocationOf(c, now)
	done := map[providerKey]bool{}
	for _, v := range views {
		if done[v.providerKey] {
			continue
		}
		done[v.providerKey] = true
		g.revocations.apply(v.providerKey, rec, now)
		if err := g.keep(ctx, v, rec); err != nil {
			g.log.WarnContext(ctx, "edge back-channel logout: the revocation is applied but not kept", "namespace", v.ns,
				"provider", v.name, "error", err)
			fault.WriteProblem(w, fault.Unavailablef(op, "the revocation could not be kept: the provider will send it again"))
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// keep sends rec to v's revocations Function, when its provider names one (ADR-0377 Decision 6).
func (g *Gate) keep(ctx context.Context, v *view, rec Revocation) error {
	if v.revocationsFn == "" {
		return nil
	}
	if g.revocations.store == nil {
		return errNoRevocationsCaller
	}
	return g.revocations.store.Keep(ctx, v.ns, v.name, rec)
}

// invalidLogout answers 400 with Back-Channel Logout 1.0 §2.8's error.
func invalidLogout(w http.ResponseWriter, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}{"invalid_request", detail})
}

// candidates are the views of every client funcd knows whose provider's issuer is iss and whose client ID aud holds,
// only of the pinned namespace's providers when a pinned caller sent the token (ADR-0353 Decision 4); foreign reports a
// match the pin left out. err is a provider that matched and could not be read (ADR-0377 Decisions 2 and 3).
func (g *Gate) candidates(ctx context.Context, iss string, aud audience, pinned v1.NamespaceName) ([]*view, bool, error) {
	if iss == "" || len(aud) == 0 {
		return nil, false, nil
	}
	list, err := g.store.List(ctx, v1.KindOIDCProvider.GVK(), store.ListOptions{})
	if err != nil {
		return nil, false, fault.Wrapf(err, fault.KindOf(err), op, "list the OIDCProviders")
	}
	var views []*view
	var foreign bool
	var errs []error
	for _, o := range list.Items {
		p, ok := o.(*v1.OIDCProvider)
		if !ok || p.Spec.Issuer != iss {
			continue
		}
		for _, client := range g.clientsIn(ctx, p, aud) {
			if pinned != "" && p.Namespace != pinned {
				foreign = true
				continue
			}
			v, err := g.load(ctx, p.Namespace, p.Name, client)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			views = append(views, v)
		}
	}
	return views, foreign, errors.Join(errs...)
}

// clientsIn are p's clients whose client ID aud holds: "" for its own, else an OIDCClient's name.
func (g *Gate) clientsIn(ctx context.Context, p *v1.OIDCProvider, aud audience) []v1.ObjectName {
	var out []v1.ObjectName
	if s, err := read(ctx, g.store, g.addons, p.Namespace, p.Name); err == nil {
		if id, _ := s.credentials(); id != "" && slices.Contains(aud, id) {
			out = append(out, "")
		}
	}
	clients, _ := clientsOf(ctx, g.store, p)
	for _, c := range clients {
		if id, _ := c.credentials(); id != "" && slices.Contains(aud, id) {
			out = append(out, c.client.Name)
		}
	}
	return out
}

// checkSignature checks raw's signature once per provider, with an algorithm its discovery lists and its keys as the
// gate fetches them (ADR-0335 Decision 7).
func (g *Gate) checkSignature(ctx context.Context, views []*view, raw string) error {
	checked := map[providerKey]bool{}
	for _, v := range views {
		if checked[v.providerKey] {
			continue
		}
		checked[v.providerKey] = true
		var algs []jose.SignatureAlgorithm
		for _, a := range v.disc.algs() {
			algs = append(algs, jose.SignatureAlgorithm(a))
		}
		if _, err := jose.ParseSignedCompact(raw, algs); err != nil {
			return errors.New("the logout token is not signed with an algorithm its provider's discovery lists")
		}
		if _, err := v.keys.VerifySignature(ctx, raw); err != nil {
			return errors.New("the logout token's signature does not verify with its provider's keys")
		}
	}
	return nil
}

// checkLogoutClaims runs ADR-0377 Decision 2's checks of the claims; the issuer and the audience matched a client.
func checkLogoutClaims(c logoutClaims, now time.Time) error {
	switch {
	case c.IssuedAt == nil:
		return errors.New("the logout token carries no iat")
	case absDuration(now.Sub(unixTime(*c.IssuedAt))) > logoutTokenMaxAge:
		return fmt.Errorf("the logout token's iat is more than %s away from now", logoutTokenMaxAge)
	case c.Expiry != nil && !now.Before(unixTime(*c.Expiry)):
		return errors.New("the logout token expired")
	case c.JTI == "":
		return errors.New("the logout token carries no jti")
	case c.Events[backchannelLogoutEvent] == nil:
		return errors.New("the logout token's events hold no back-channel logout event")
	case c.SID == "" && c.Subject == "":
		return errors.New("the logout token names neither a sid nor a sub")
	case len(c.Nonce) > 0:
		return errors.New("the logout token carries a nonce")
	}
	return nil
}

// revocationOf is the record a checked token gives: its session when it names a sid, else every session of its
// subject issued at or before its iat, each kept revocationRetention from now (ADR-0377 Decision 4).
func revocationOf(c logoutClaims, now time.Time) Revocation {
	r := Revocation{SID: c.SID, Sub: c.Subject, ExpiresAt: now.Add(revocationRetention)}
	if c.SID == "" {
		r.Before = unixTime(*c.IssuedAt)
	}
	return r
}

func unixTime(seconds float64) time.Time { return time.Unix(int64(seconds), 0) }

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
