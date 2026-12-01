package lab

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

const (
	// a2aEntryShortExpiry is the lab Dex's ID token lifetime during the
	// token lifetime stage, under klaus-gateway's least lifetime of a
	// platform token (a2aServer.minTokenLifetime, 25m by default): every
	// token the exchange issues then has too little left.
	a2aEntryShortExpiry = 10 * time.Minute
	// a2aEntryShortLived is klaus-gateway's answer to such a token, with
	// HTTP 502 (pkg/a2aserver/auth.go).
	a2aEntryShortLived = "too short-lived for a turn"

	// dexConfigSecret holds the lab Dex's configuration (dex.yaml.tmpl).
	dexConfigSecret = "dex-config" // #nosec G101 -- a Secret's name
	dexConfigKey    = "config.yaml"
)

// tokenLifetime proves klaus-gateway refuses a platform token that cannot
// outlive a turn: the lab Dex issues short tokens for this stage only, the
// entry's exchange gets one for each issuer's token, and the agent's card
// and a request answer 502; once Dex is back to its default the same
// tokens reach the agent again.
func (p *a2aEntryProof) tokenLifetime() {
	tokens, ok := p.issuerTokens()
	if !ok {
		return
	}
	stop := restoreDexOnSignal(p.cfg)
	defer stop()
	p.dexShortened = true
	err := applyDexWith(p.cfg, a2aEntryShortExpiry.String())
	if !p.checkErr(err, fmt.Sprintf("the lab Dex with ID tokens of %s", a2aEntryShortExpiry)) {
		p.checkErr(p.restoreDex(), "the lab Dex back to its default token lifetime")
		return
	}
	left, err := p.exchangedLifetime(tokens[a2aEntryLabIssuerName], func(left time.Duration) bool { return left <= a2aEntryShortExpiry })
	p.check(err == nil, "the exchange at the lab Dex issues a token with %s left (%v), want at most %s", left.Round(time.Second), err, a2aEntryShortExpiry)
	if err != nil {
		p.checkErr(p.restoreDex(), "the lab Dex back to its default token lifetime")
		return
	}
	relay := tenantOf(defaultOrganization, a2aEntryRelayAgent)
	getTask := map[string]any{"id": "a2a-entry-token-lifetime", a2aTenantParam: relay}
	for _, issuer := range []string{a2aEntryLabIssuerName, a2aEntryOutsideIssuerName} {
		status, body := p.card(tokens[issuer], agentCardPath(relay))
		p.check(status == http.StatusBadGateway && strings.Contains(string(body), a2aEntryShortLived),
			"%s issuer, exchanged for a %s token: the relay agent's card HTTP %d %.120q, want 502 %q", issuer, a2aEntryShortExpiry, status, body, a2aEntryShortLived)
		r := p.rpc(tokens[issuer], "/a2a", "GetTask", getTask)
		p.check(r.status == http.StatusBadGateway && strings.Contains(string(r.body), a2aEntryShortLived),
			"%s issuer, exchanged for a %s token: GetTask %s, want HTTP 502 %q", issuer, a2aEntryShortExpiry, r, a2aEntryShortLived)
	}
	if !p.checkErr(p.restoreDex(), "the lab Dex back to its default token lifetime") {
		return
	}
	left, err = p.exchangedLifetime(tokens[a2aEntryLabIssuerName], func(left time.Duration) bool { return left > a2aEntryShortExpiry })
	p.check(err == nil, "Dex's default lifetime again: the exchange issues a token with %s left (%v)", left.Round(time.Second), err)
	if err != nil {
		return
	}
	for _, issuer := range []string{a2aEntryLabIssuerName, a2aEntryOutsideIssuerName} {
		status, body := p.card(tokens[issuer], agentCardPath(relay))
		p.check(status == http.StatusOK, "%s issuer, Dex's default lifetime again: the relay agent's card HTTP %d %.120q, want 200", issuer, status, body)
	}
}

// a2aEntryExchangeSettle bounds how long the lab Dex's exchange may fail
// after a roll: its exchange connector for the lab issuer is Dex itself,
// reached through its Service while the old pod drains.
const a2aEntryExchangeSettle = 90 * time.Second

// exchangedLifetime exchanges subject at the lab Dex as agentgateway does
// until the token it issues has a lifetime want accepts, and returns that
// lifetime, or the last answer once a2aEntryExchangeSettle has passed.
func (p *a2aEntryProof) exchangedLifetime(subject string, want func(time.Duration) bool) (time.Duration, error) {
	deadline := time.Now().Add(a2aEntryExchangeSettle)
	for {
		platform, err := p.platformToken(subject, a2aEntryLabConnector)
		var left time.Duration
		if err == nil {
			left, err = tokenLifetimeLeft(platform)
		}
		if err == nil && !want(left) {
			err = fmt.Errorf("not the lifetime this side of the change issues")
		}
		if err == nil || time.Now().After(deadline) {
			return left, err
		}
		time.Sleep(2 * time.Second)
	}
}

// restoreDex renders the lab Dex as `agentlab reload` does, which puts
// its default token lifetime back, when this run shortened it.
func (p *a2aEntryProof) restoreDex() error {
	if !p.dexShortened {
		return nil
	}
	if err := ApplyDex(p.cfg); err != nil {
		return err
	}
	p.dexShortened = false
	note("the lab Dex issues tokens with its default lifetime again")
	return nil
}

// restoreLeftoverDexExpiry puts the lab Dex's default token lifetime back
// when a run that shortened it was killed before its restore: only that
// stage renders an expiry into Dex's configuration.
func restoreLeftoverDexExpiry(cfg *config.Config) error {
	k, err := labKube()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	secret, err := k.clientset.CoreV1().Secrets(componentDex).Get(ctx, dexConfigSecret, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the lab Dex's configuration: %w", err)
	}
	if !dexConfigShortened(secret.Data[dexConfigKey]) {
		return nil
	}
	note("the lab Dex still issues an earlier run's short tokens: rendering it with its default lifetime")
	return ApplyDex(cfg)
}

// dexConfigShortened reports whether a Dex configuration sets a token
// lifetime, which only the token lifetime stage renders.
func dexConfigShortened(config []byte) bool {
	for line := range strings.SplitSeq(string(config), "\n") {
		if strings.TrimRight(line, " ") == "expiry:" {
			return true
		}
	}
	return false
}

// restoreDexOnSignal renders the lab Dex with its default token lifetime
// when the proof is interrupted, then lets the signal take its course. The
// returned func stops the watch.
func restoreDexOnSignal(cfg *config.Config) func() {
	sigs := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigs:
			signal.Stop(sigs)
			if err := ApplyDex(cfg); err != nil {
				warn("restoring the lab Dex's token lifetime after %s: %v; `agentlab reload` restores it", sig, err)
			}
			resignal(sig)
		case <-done:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			signal.Stop(sigs)
			close(done)
		})
	}
}

// tokenLifetimeLeft is the time a JWT has left before its exp.
func tokenLifetimeLeft(token string) (time.Duration, error) {
	claims, err := decodeJWTClaims(token)
	if err != nil {
		return 0, err
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return 0, fmt.Errorf("the token states no exp")
	}
	return time.Until(time.Unix(int64(exp), 0)), nil
}
