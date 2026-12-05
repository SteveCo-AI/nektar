package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kryptokrates/nektar/internal/buildinfo"
)

func buildTestReleaseArchive(t *testing.T, goos string, binPayload []byte) ([]byte, string) {
	t.Helper()
	if goos == "windows" {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		fw, err := zw.Create("nektar.exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(binPayload); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes(), "nektar-windows-amd64.zip"
	}
	assetName := fmt.Sprintf("nektar-%s-%s.tar.gz", goos, runtime.GOARCH)
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "nektar",
		Mode:     0o755,
		Size:     int64(len(binPayload)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binPayload); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gw.Close()
	return buf.Bytes(), assetName
}

func TestExecuteVerifiedUpgrade_Ed25519AndSHA256FailClosed(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEKTAR_ALLOW_TEST_RELEASE_KEY", "1")
	t.Setenv("NEKTAR_TEST_RELEASE_PUBKEY_HEX", hex.EncodeToString(pub))
	t.Setenv("NEKTAR_ALLOW_LOCAL_PEERS", "1")

	origVer := buildinfo.Version
	buildinfo.Version = "0.1.0"
	defer func() { buildinfo.Version = origVer }()

	goos := runtime.GOOS
	goarch := runtime.GOARCH
	if goos == "windows" {
		goarch = "amd64"
	}
	newBin := []byte("MOCK-NEKTAR-V0.2.0-BINARY-PAYLOAD")
	archiveBytes, assetName := buildTestReleaseArchive(t, goos, newBin)
	sum := sha256.Sum256(archiveBytes)
	sumsBody := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), assetName)
	validSigHex := hex.EncodeToString(ed25519.Sign(priv, []byte(sumsBody))) + "\n"
	wrongSigHex := hex.EncodeToString(ed25519.Sign(wrongPriv, []byte(sumsBody))) + "\n"

	mode := "valid"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			assets := []githubReleaseAsset{
				{Name: assetName, BrowserDownloadURL: srv.URL + "/dl/" + assetName, Size: int64(len(archiveBytes))},
				{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS", Size: int64(len(sumsBody))},
			}
			if mode != "missing-sig" {
				assets = append(assets, githubReleaseAsset{
					Name:               "SHA256SUMS.ed25519",
					BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS.ed25519",
				})
			}
			_ = json.NewEncoder(w).Encode(githubReleaseMeta{
				TagName: "v0.2.0",
				HTMLURL: srv.URL + "/tag/v0.2.0",
				Assets:  assets,
			})
		case "/dl/SHA256SUMS":
			_, _ = w.Write([]byte(sumsBody))
		case "/dl/SHA256SUMS.ed25519":
			if mode == "bad-sig" {
				_, _ = w.Write([]byte(wrongSigHex))
				return
			}
			_, _ = w.Write([]byte(validSigHex))
		case "/dl/" + assetName:
			if mode == "tampered-archive" {
				tampered := append([]byte(nil), archiveBytes...)
				tampered[len(tampered)-1] ^= 0xff
				_, _ = w.Write(tampered)
				return
			}
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	target := filepath.Join(t.TempDir(), "nektar-test-bin")
	if err := os.WriteFile(target, []byte("OLD-V0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing Ed25519 signature MUST fail closed without touching existing binary!
	mode = "missing-sig"
	if _, err := executeVerifiedUpgrade(context.Background(), srv.Client(), srv.URL+"/releases/latest", goos, goarch, target, false); err == nil {
		t.Fatal("expected missing SHA256SUMS.ed25519 to fail closed")
	}
	gotDisk, _ := os.ReadFile(target)
	if string(gotDisk) != "OLD-V0.1.0" {
		t.Fatalf("existing binary modified on missing sig: %q", string(gotDisk))
	}

	// 2. Wrong Ed25519 signature MUST fail closed!
	mode = "bad-sig"
	if _, err := executeVerifiedUpgrade(context.Background(), srv.Client(), srv.URL+"/releases/latest", goos, goarch, target, false); err == nil {
		t.Fatal("expected invalid Ed25519 signature to fail closed")
	}

	// 3. Tampered archive bytes (SHA-256 mismatch) MUST fail closed!
	mode = "tampered-archive"
	if _, err := executeVerifiedUpgrade(context.Background(), srv.Client(), srv.URL+"/releases/latest", goos, goarch, target, false); err == nil {
		t.Fatal("expected SHA-256 mismatch to fail closed")
	}
	gotDisk, _ = os.ReadFile(target)
	if string(gotDisk) != "OLD-V0.1.0" {
		t.Fatalf("existing binary modified on tampered archive: %q", string(gotDisk))
	}

	// 4. Valid Ed25519 signature + matching SHA-256 replaces binary atomically!
	mode = "valid"
	res, err := executeVerifiedUpgrade(context.Background(), srv.Client(), srv.URL+"/releases/latest", goos, goarch, target, false)
	if err != nil {
		t.Fatalf("valid upgrade failed: %v", err)
	}
	if !res.Upgraded || res.InstalledVersion != "0.2.0" {
		t.Fatalf("unexpected upgrade result: %+v", res)
	}
	gotDisk, err = os.ReadFile(target)
	if err != nil || !bytes.Equal(gotDisk, newBin) {
		t.Fatalf("upgraded binary mismatch: err=%v got=%q", err, string(gotDisk))
	}
}
