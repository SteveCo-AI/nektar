package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"
	bdnsmod "github.com/lightwebinc/bdns/module"
	"github.com/lightwebinc/bdns/zonerec"
	"github.com/lightwebinc/bweb/siterec"
)

type fakeHydratedLookup struct{}

func (fakeHydratedLookup) AdmissionMode() module.AdmissionMode            { return module.AdmitWholeTx }
func (fakeHydratedLookup) SpendNotificationMode() module.SpendNotificationMode { return module.SpendNone }
func (fakeHydratedLookup) OutputAdmittedByTopic(context.Context, *module.OutputAdmittedByTopic) error {
	return nil
}
func (fakeHydratedLookup) OutputEvicted(context.Context, *transaction.Outpoint) error { return nil }
func (fakeHydratedLookup) GetDocumentation() string                                   { return "test hydrated" }
func (fakeHydratedLookup) GetMetaData() *overlay.MetaData                             { return &overlay.MetaData{Name: "ls_test_hydrated"} }
func (fakeHydratedLookup) Lookup(_ context.Context, _ *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	beef := []byte{0x01, 0x01, 0x01, 0x01}
	ctxBytes := []byte("merkle-context-proof-bytes")
	return &lookup.LookupAnswer{
		Type:    lookup.AnswerTypeOutputList,
		Outputs: []*lookup.OutputListItem{{Beef: beef, OutputIndex: 2}},
		Result: []module.HydratedOutput{{
			Beef:        beef,
			OutputIndex: 2,
			Context:     ctxBytes,
		}},
	}, nil
}

func TestFourPillarsHubMountsDynamicTopicsAndHydratedLookup(t *testing.T) {
	node, err := NewNode(Config{
		Network:       "memory",
		DBPath:        ":memory:",
		EnableFinger:  true,
		EnableBbox:    true,
		EnableBstore:  true,
		EnableBorg:    true,
		EnableBsecret: true,
		EnableBdns:    true,
		EnableBweb:    true,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close() }()

	// Mount fake hydrated lookup to verify HydratedOutput.Context wire serialization.
	node.mountModule(module.Module{
		Lookups: map[string]module.LookupService{"ls_test_hydrated": fakeHydratedLookup{}},
	})

	lookups := node.Lookups()
	for _, want := range []string{"ls_nektar", "ls_finger", "ls_bbox", "ls_bstore", "ls_borg", "ls_bsecret", "ls_bdns", "ls_bweb"} {
		if !slices.Contains(lookups, want) {
			t.Fatalf("expected lookup %q mounted on Hub, got %v", want, lookups)
		}
	}
	if node.DefaultBorgHall() != "nektar_nektarborg" {
		t.Fatalf("expected default borg hall nektar_nektarborg, got %q", node.DefaultBorgHall())
	}
	if node.DefaultBsecretCrypt() != "nektar_nektarsecr" {
		t.Fatalf("expected default bsecret crypt nektar_nektarsecr, got %q", node.DefaultBsecretCrypt())
	}

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	// 1. Dynamic onboarding of BDNS_ZONES and BWEB_SITES over POST /admin/topics.
	zoneHex := "1111111111111111111111111111111122222222222222222222222222222222"
	siteHex := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	askBody, _ := json.Marshal(map[string]any{
		"id":          "local-publisher",
		"ttl_seconds": 300,
		"settings": map[string][]string{
			"BDNS_ZONES": {zoneHex},
			"BWEB_SITES": {siteHex},
		},
	})
	resp, err := srv.Client().Post(srv.URL+"/admin/topics", "application/json", bytes.NewReader(askBody))
	if err != nil {
		t.Fatalf("POST /admin/topics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /admin/topics, got %d", resp.StatusCode)
	}
	zParsed, _ := bdnsmod.ParseZone(zoneHex)
	sParsed, _ := siterec.ParseSiteID(siteHex)
	topics := node.Topics()
	if !slices.Contains(topics, zonerec.Topic(zParsed)) {
		t.Fatalf("expected dynamic tm_bdns topic %q mounted, got %v", zonerec.Topic(zParsed), topics)
	}
	if !slices.Contains(topics, siterec.Topic(sParsed)) {
		t.Fatalf("expected dynamic tm_bweb topic %q mounted, got %v", siterec.Topic(sParsed), topics)
	}

	// 2. Verify HydratedOutput.Context survives POST /lookup HTTP JSON serialization.
	qBody, _ := json.Marshal(lookup.LookupQuestion{Service: "ls_test_hydrated", Query: json.RawMessage(`{}`)})
	lResp, err := srv.Client().Post(srv.URL+"/lookup", "application/json", bytes.NewReader(qBody))
	if err != nil {
		t.Fatalf("POST /lookup: %v", err)
	}
	defer lResp.Body.Close()
	var wire struct {
		Type    string `json:"type"`
		Outputs []struct {
			Beef        string `json:"beef"`
			OutputIndex uint32 `json:"outputIndex"`
			Context     string `json:"context"`
		} `json:"outputs"`
	}
	if err := json.NewDecoder(lResp.Body).Decode(&wire); err != nil {
		t.Fatalf("decode lookup response: %v", err)
	}
	if wire.Type != "output-list" || len(wire.Outputs) != 1 {
		t.Fatalf("unexpected lookup wire: %+v", wire)
	}
	gotCtx, err := base64.StdEncoding.DecodeString(wire.Outputs[0].Context)
	if err != nil || string(gotCtx) != "merkle-context-proof-bytes" {
		t.Fatalf("HydratedOutput.Context dropped or corrupted: %q (err=%v)", string(gotCtx), err)
	}
}
