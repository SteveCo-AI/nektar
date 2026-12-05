package server

import (
	"context"
	"errors"
	"strings"

	"github.com/kryptokrates/nektar/internal/discovery"
)

// HandleToolInput is the MCP / REST input for the `handle` tool (`claim`, `show`, `resolve`).
type HandleToolInput struct {
	Action       string   `json:"action"`                 // claim | show | resolve
	Handle       string   `json:"handle,omitempty"`       // e.g. "alice" or "alice@nektar.run"
	Domain       string   `json:"domain,omitempty"`       // default "nektar.run"
	RegisterURL  string   `json:"registerUrl,omitempty"`  // optional custom registry origin
	Messagebox   string   `json:"messagebox,omitempty"`   // optional bbox office override
	PublicURL    string   `json:"publicUrl,omitempty"`    // optional public URL
	SellDomains  []string `json:"sellDomains,omitempty"`  // optional sell domains
	SkipRegister bool     `json:"skipRegister,omitempty"` // publish bfinger only
}

// ExecHandle claims, inspects, or resolves a LightBSV `<handle>@<domain>` identity via `bfinger` + BRC-169.
func (tb *Toolbox) ExecHandle(ctx context.Context, in HandleToolInput) (any, error) {
	if tb == nil || tb.disc == nil {
		return nil, errors.New("server: discovery service unavailable")
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		if strings.TrimSpace(in.Handle) != "" {
			if strings.Contains(in.Handle, "@") {
				action = "resolve"
			} else {
				action = "claim"
			}
		} else {
			action = "show"
		}
	}
	switch action {
	case "show", "status", "get":
		rec, ok := tb.disc.LocalClaimedHandle()
		return map[string]any{
			"ok":          true,
			"claimed":     ok,
			"handle":      rec.Handle,
			"domain":      rec.Domain,
			"acct":        rec.Acct,
			"identityKey": tb.mem.Chain().IdentityPubHex(),
			"messagebox":  rec.Messagebox,
			"fingerTxId":  rec.FingerTxID,
		}, nil
	case "resolve", "lookup":
		target := strings.TrimSpace(in.Handle)
		if target == "" {
			return nil, errors.New("server: handle is required for action=resolve")
		}
		if !strings.Contains(target, "@") {
			dom := strings.TrimSpace(in.Domain)
			if dom == "" {
				dom = "nektar.run"
			}
			target = target + "@" + dom
		}
		peer, err := tb.disc.ResolveAgentCtx(ctx, target)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":          true,
			"acct":        target,
			"identityKey": peer.Pub,
			"messagebox":  peer.BboxOffice,
			"publicUrl":   peer.PublicURL,
			"hosts":       peer.Hosts,
		}, nil
	case "claim", "register":
		if strings.TrimSpace(in.Handle) == "" {
			return nil, errors.New("server: handle is required for action=claim")
		}
		office := strings.TrimSpace(in.Messagebox)
		if office == "" && tb.broker != nil {
			office = tb.broker.PrimaryBboxOffice()
		}
		return tb.disc.ClaimHandleCtx(ctx, in.Handle, discovery.ClaimHandleOptions{
			Domain:       in.Domain,
			RegisterURL:  in.RegisterURL,
			Messagebox:   office,
			PublicURL:    in.PublicURL,
			SellDomains:  in.SellDomains,
			SkipRegister: in.SkipRegister,
		})
	default:
		return nil, errors.New("server: handle action must be one of: claim, show, resolve")
	}
}
