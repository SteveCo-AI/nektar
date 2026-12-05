package gauntlet_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
)

// TestGauntlet5_DualHubGASPSyncAndEUTakedownWithoutResurrection executes Scenario 5 of the Mainnet Chaos Gauntlet:
//  1. Spins up Hub 1 ("Hetzner") + Hub 2 ("GCP") with BRC-88 GASP peer sync + ChirpHost object serving.
//  2. Two independent Sellers publish `good/capsule` and `illegal/capsule` onto Hub 1 -> Hub 2 syncs both via GASP!
//  3. Operator executes an EU DSA takedown (`HTTP 451`) on Hub 1 for `illegal/capsule` (both `txid:` tombstone on
//     Hub 1 and `sha256:` CHIRP blob block) while Hub 2 STILL temporarily holds `illegal/capsule`!
//  4. Runs 3 bidirectional GASP sync rounds (`Hub 1 <-> Hub 2`) -> proves:
//     - Hub 1 `.beef` file for the illegal tx is physically purged from disk
//     - Hub 1 NEVER resurrects `illegal/capsule` from Hub 2 across repeated GASP rounds
//     - Fetching the blocked CHIRP blob returns `HTTP 451 Unavailable For Legal Reasons` + RFC 7725 `Link` header
//     - `good/capsule` remains 100% queryable and intact on both Hub 1 and Hub 2!
func TestGauntlet5_DualHubGASPSyncAndEUTakedownWithoutResurrection(t *testing.T) {
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	dl1 := policy.NewDenyList(filepath.Join(t.TempDir(), "hetzner-deny.txt"), "https://nektar.run/legal/takedown", "abuse@nektar.run")
	dl2 := policy.NewDenyList(filepath.Join(t.TempDir(), "gcp-deny.txt"), "https://nektar.run/legal/takedown", "abuse@nektar.run")

	hub1 := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:     "overlay1-hetzner",
		shared:   shared,
		withHub:  true,
		denyList: dl1,
		withHTTP: true,
	})
	hub2 := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:      "overlay2-gcp",
		shared:    shared,
		withHub:   true,
		gaspPeers: []string{hub1.hubTS.URL},
		denyList:  dl2,
		withHTTP:  true,
	})

	// Also mount ChirpHost with dl1 to verify HTTP 451 + RFC 7725 Link header on blocked sha256 blobs!
	chirp1, err := bstack.NewChirpHost(ctx, t.TempDir(), "", nil)
	require.NoError(t, err)
	chirp1.SetDenyList(dl1)
	chirpMux := http.NewServeMux()
	chirp1.RegisterRoutes(chirpMux)
	chirpTS := httptest.NewServer(chirpMux)
	defer chirpTS.Close()

	goodBlob := []byte("clean verifiable European energy grid research capsule")
	badBlob := []byte("compromised abusive payload subject to EU DSA takedown notice #2026-99")
	goodStore := bstack.NewMemoryObjectStore()
	badStore := bstack.NewMemoryObjectStore()
	_, goodRoot, goodHashes, err := bstack.StoreChirpWithHashes(goodStore, goodBlob)
	require.NoError(t, err)
	_, badRoot, badHashes, err := bstack.StoreChirpWithHashes(badStore, badBlob)
	require.NoError(t, err)
	require.NoError(t, bstack.UploadChirpClosure(ctx, nil, chirpTS.Client(), chirpTS.URL, goodRoot, goodStore, goodHashes, 3600))
	require.NoError(t, bstack.UploadChirpClosure(ctx, nil, chirpTS.Client(), chirpTS.URL, badRoot, badStore, badHashes, 3600))
	goodSum := sha256.Sum256(goodBlob)
	badSum := sha256.Sum256(badBlob)
	badSHA := hex.EncodeToString(badSum[:])

	// Two independent Sellers publish OfferAds onto Hub 1 (`domains: ["science"]` and `["contraband"]`).
	sellerGood := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:     "seller-good",
		shared:   shared,
		hubURLs:  []string{hub1.hubTS.URL},
		withHTTP: true,
	})
	sellerBad := openGauntletNode(t, ctx, gauntletNodeOpts{
		name:     "seller-bad",
		shared:   shared,
		hubURLs:  []string{hub1.hubTS.URL},
		withHTTP: true,
	})

	_, err = spendpolicy.ApprovePolicyPreset(sellerGood.mem.DB(), sellerGood.eng.Policy(), "seller", nil, "gauntlet")
	require.NoError(t, err)
	_, err = spendpolicy.ApprovePolicyPreset(sellerBad.mem.DB(), sellerBad.eng.Policy(), "seller", nil, "gauntlet")
	require.NoError(t, err)

	_, err = sellerGood.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "clean-science-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 120,
		Domains:   []string{"science"},
	})
	require.NoError(t, err)
	nPub, err := sellerGood.broker.PublishBoxAds(ctx)
	t.Logf("PublishBoxAds(good): n=%d err=%v hosts=%v", nPub, err, sellerGood.disc.ActiveHosts())
	require.NoError(t, err)
	allAns, allErr := hub1.hubNode.Lookup(ctx, &lookup.LookupQuestion{Service: bstack.LookupService, Query: []byte(`{}`)})
	t.Logf("hub1 Lookup({}): err=%v outputs=%d", allErr, len(allAns.Outputs))
	goodTxID := firstHubBoxTxID(t, ctx, hub1, "clean-science-box")
	require.NotEmpty(t, goodTxID)

	_, err = sellerBad.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "abusive-contraband-box",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 120,
		Domains:   []string{"contraband"},
	})
	require.NoError(t, err)
	_, err = sellerBad.broker.PublishBoxAds(ctx)
	require.NoError(t, err)
	badTxID := firstHubBoxTxID(t, ctx, hub1, "abusive-contraband-box")
	require.NotEmpty(t, badTxID)

	// 1. Sync Hub 2 from Hub 1 via BRC-88 GASP -> both ads replicate cleanly to Hub 2!
	syncRes1, err := hub2.hubNode.SyncFromPeer(ctx, hub1.hubTS.URL)
	require.NoError(t, err)
	require.GreaterOrEqual(t, syncRes1.Admitted, 2)
	require.Equal(t, 1, countHubBoxesByName(t, ctx, hub2, "clean-science-box"))
	require.Equal(t, 1, countHubBoxesByName(t, ctx, hub2, "abusive-contraband-box"))

	// 2. Execute EU Takedown on Hub 1 (`Tombstone("txid:<badTxID>")` + `sha256:<badSHA>`) BEFORE Hub 2 tombstones!
	_, err = hub1.hubNode.Tombstone(ctx, "txid:"+badTxID, "DSA Takedown #2026-99", false)
	require.NoError(t, err)
	_, err = dl1.AddRule("sha256:"+badSHA, "DSA Takedown #2026-99", false)
	require.NoError(t, err)

	// Verify `.beef` file on Hub 1 disk was physically removed!
	badBeefGlob, _ := filepath.Glob(filepath.Join(hub1.hubNode.DataDir(), "overlay", "blobs", "*", badTxID+".beef"))
	require.Empty(t, badBeefGlob, "tombstoned .beef file must be deleted from Hub 1 disk")

	// Verify Hub 1 immediately hides `abusive-contraband-box` while preserving `clean-science-box`!
	require.Equal(t, 0, countHubBoxesByName(t, ctx, hub1, "abusive-contraband-box"))
	require.Equal(t, 1, countHubBoxesByName(t, ctx, hub1, "clean-science-box"))

	// Verify ChirpHost returns HTTP 451 + RFC 7725 Link header on blocked blob while serving good blob 200 OK!
	badObjURL := bstack.ChirpObjectURL(chirpTS.URL, badRoot, badSum)
	badResp, err := http.Get(badObjURL)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	require.Equal(t, http.StatusUnavailableForLegalReasons, badResp.StatusCode)
	require.Contains(t, badResp.Header.Get("Link"), `rel="blocked-by"`)

	goodObjURL := bstack.ChirpObjectURL(chirpTS.URL, goodRoot, goodSum)
	goodResp, err := http.Get(goodObjURL)
	require.NoError(t, err)
	_ = goodResp.Body.Close()
	require.Equal(t, http.StatusOK, goodResp.StatusCode)

	// 3. Run 3 GASP sync rounds from Hub 2 (which STILL has `badTxID`!) back into Hub 1 ->
	//    Hub 1's blobless tombstone + DenyList MUST prevent GASP resurrection!
	for round := range 3 {
		res, sErr := hub1.hubNode.SyncFromPeer(ctx, hub2.hubTS.URL)
		require.NoError(t, sErr, "GASP round %d", round+1)
		require.Equal(t, 0, countHubBoxesByName(t, ctx, hub1, "abusive-contraband-box"),
			"tombstoned txid must NEVER be resurrected by GASP from sibling Hub (round=%d, res=%+v)", round+1, res)
		require.Equal(t, 1, countHubBoxesByName(t, ctx, hub1, "clean-science-box"))
	}

	// 4. Tombstone on Hub 2 as well -> both replicas return 0 for `abusive-contraband-box` and 1 for `clean-science-box`!
	_, err = hub2.hubNode.Tombstone(ctx, "txid:"+badTxID, "DSA Takedown #2026-99", false)
	require.NoError(t, err)
	require.Equal(t, 0, countHubBoxesByName(t, ctx, hub2, "abusive-contraband-box"))
	require.Equal(t, 1, countHubBoxesByName(t, ctx, hub2, "clean-science-box"))
}

func firstHubBoxTxID(t *testing.T, ctx context.Context, h *gauntletNode, boxName string) string {
	t.Helper()
	qBytes, _ := json.Marshal(map[string]any{"kind": bstack.KindBox, "boxName": boxName})
	ans, err := h.hubNode.Lookup(ctx, &lookup.LookupQuestion{
		Service: bstack.LookupService,
		Query:   qBytes,
	})
	require.NoError(t, err)
	require.NotNil(t, ans)
	require.NotEmpty(t, ans.Outputs)
	_, _, txHash, pErr := guard.ParseBEEF(ans.Outputs[0].Beef, guard.DefaultBound)
	require.NoError(t, pErr)
	return txHash.String()
}

func countHubBoxesByName(t *testing.T, ctx context.Context, h *gauntletNode, boxName string) int {
	t.Helper()
	qBytes, _ := json.Marshal(map[string]any{"kind": bstack.KindBox, "boxName": boxName})
	ans, err := h.hubNode.Lookup(ctx, &lookup.LookupQuestion{
		Service: bstack.LookupService,
		Query:   qBytes,
	})
	require.NoError(t, err)
	if ans == nil {
		return 0
	}
	return len(ans.Outputs)
}
