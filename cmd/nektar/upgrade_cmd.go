package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/core"
)

const (
	defaultGitHubReleaseAPIURL = "https://api.github.com/repos/kryptokrates/nektar/releases/latest"
	maxReleaseArchiveBytes     = 128 << 20
	maxReleaseSumsBytes        = 256 << 10
)

type githubReleaseMeta struct {
	TagName string               `json:"tag_name"`
	HTMLURL string               `json:"html_url"`
	Assets  []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

func releaseHTTPClient() *http.Client {
	if os.Getenv("NEKTAR_ALLOW_TEST_RELEASE_KEY") == "1" {
		return core.SafeHTTPClientForNetwork("testnet", 60*time.Second)
	}
	return core.SafeHTTPClientForNetwork("main", 60*time.Second)
}

func effectiveReleaseAPIURL() string {
	if os.Getenv("NEKTAR_ALLOW_TEST_RELEASE_KEY") == "1" {
		if over := strings.TrimSpace(os.Getenv("NEKTAR_UPGRADE_API_URL")); over != "" {
			return over
		}
	}
	return defaultGitHubReleaseAPIURL
}

func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Print machine-readable JSON build & protocol metadata")
	check := fs.Bool("check", false, "Query GitHub Releases for newer verified versions")
	verifySums := fs.Bool("verify-sums", false, "Verify <SHA256SUMS> <SHA256SUMS.ed25519> offline against embedded Ed25519 release key")
	_ = fs.Parse(args)

	if *verifySums {
		rest := fs.Args()
		if len(rest) != 2 {
			return errors.New("usage: nektar version --verify-sums <SHA256SUMS> <SHA256SUMS.ed25519>")
		}
		sumsRaw, err := os.ReadFile(rest[0])
		if err != nil {
			return err
		}
		sigRaw, err := os.ReadFile(rest[1])
		if err != nil {
			return err
		}
		if err := buildinfo.VerifyChecksumsEd25519(sumsRaw, sigRaw); err != nil {
			return err
		}
		if *asJSON {
			return printJSON(map[string]any{"ok": true, "verified": rest[0]})
		}
		fmt.Printf("✓ verified Ed25519 release signature for %s\n", rest[0])
		return nil
	}

	summary := buildinfo.Summary()
	if *check {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		rel, err := fetchLatestRelease(ctx, releaseHTTPClient(), effectiveReleaseAPIURL())
		if err != nil {
			return fmt.Errorf("version check failed: %w", err)
		}
		latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
		newer := isNewerSemver(buildinfo.CleanVersion(), latest)
		summary["latestVersion"] = latest
		summary["updateAvailable"] = newer
		summary["releaseUrl"] = rel.HTMLURL
		if *asJSON {
			return printJSON(summary)
		}
		if newer {
			fmt.Printf("nektar v%s -> update available: v%s (%s)\nRun `nektar upgrade` to verify & install.\n",
				buildinfo.CleanVersion(), latest, rel.HTMLURL)
		} else {
			fmt.Printf("nektar v%s is up to date (latest: v%s)\n", buildinfo.CleanVersion(), latest)
		}
		return nil
	}

	if *asJSON {
		return printJSON(summary)
	}
	commitSuffix := ""
	if buildinfo.Commit != "" && buildinfo.Commit != "dev" {
		commitSuffix = " (" + buildinfo.Commit + ")"
	}
	fmt.Printf("nektar v%s%s (pure-Go single binary — LightBSV + Rúnar + Cedar + Mangle + SQLite + MCP)\n",
		buildinfo.CleanVersion(), commitSuffix)
	return nil
}

func cmdUpgrade(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "Only check whether an update is available without installing")
	force := fs.Bool("force", false, "Reinstall even when current version >= latest release")
	targetPath := fs.String("target", "", "Override target binary path (defaults to running executable)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	_ = fs.Parse(args)

	if *checkOnly {
		var vArgs []string
		vArgs = append(vArgs, "--check")
		if *asJSON {
			vArgs = append(vArgs, "--json")
		}
		return cmdVersion(vArgs)
	}

	destPath := strings.TrimSpace(*targetPath)
	if destPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable path: %w", err)
		}
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
			destPath = resolved
		} else {
			destPath = exe
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := executeVerifiedUpgrade(ctx, releaseHTTPClient(), effectiveReleaseAPIURL(), runtime.GOOS, runtime.GOARCH, destPath, *force)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}
	if !res.Upgraded {
		fmt.Printf("nektar v%s is already up to date (latest: v%s)\n", res.PreviousVersion, res.InstalledVersion)
		return nil
	}
	fmt.Printf("✓ upgraded nektar v%s -> v%s (%s, Ed25519 + SHA-256 %s verified)\n",
		res.PreviousVersion, res.InstalledVersion, res.TargetPath, res.ArchiveSHA256[:16])
	return nil
}

type upgradeResult struct {
	Upgraded         bool   `json:"upgraded"`
	PreviousVersion  string `json:"previousVersion"`
	InstalledVersion string `json:"installedVersion"`
	AssetName        string `json:"assetName,omitempty"`
	ArchiveSHA256    string `json:"archiveSha256,omitempty"`
	TargetPath       string `json:"targetPath"`
}

func releaseArchiveName(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64", "linux/arm64", "darwin/arm64", "darwin/amd64":
		return fmt.Sprintf("nektar-%s-%s.tar.gz", goos, goarch), nil
	case "windows/amd64":
		return "nektar-windows-amd64.zip", nil
	default:
		return "", fmt.Errorf("upgrade: no prebuilt release archive for %s/%s", goos, goarch)
	}
}

func executeVerifiedUpgrade(ctx context.Context, cli *http.Client, apiURL, goos, goarch, destPath string, force bool) (*upgradeResult, error) {
	rel, err := fetchLatestRelease(ctx, cli, apiURL)
	if err != nil {
		return nil, err
	}
	curVer := buildinfo.CleanVersion()
	latestVer := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	if latestVer == "" {
		return nil, errors.New("upgrade: release missing tag_name")
	}
	if !force && !isNewerSemver(curVer, latestVer) {
		return &upgradeResult{
			Upgraded:         false,
			PreviousVersion:  curVer,
			InstalledVersion: latestVer,
			TargetPath:       destPath,
		}, nil
	}

	assetName, err := releaseArchiveName(goos, goarch)
	if err != nil {
		return nil, err
	}
	var archiveURL, sumsURL, sigURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			archiveURL = a.BrowserDownloadURL
		case "SHA256SUMS":
			sumsURL = a.BrowserDownloadURL
		case "SHA256SUMS.ed25519":
			sigURL = a.BrowserDownloadURL
		}
	}
	if archiveURL == "" || sumsURL == "" {
		return nil, fmt.Errorf("upgrade: release v%s missing %s or SHA256SUMS", latestVer, assetName)
	}
	if sigURL == "" {
		return nil, fmt.Errorf("upgrade: release v%s missing SHA256SUMS.ed25519 (%w)", latestVer, buildinfo.ErrMissingReleaseSignature)
	}

	sumsRaw, err := downloadBoundedBytes(ctx, cli, sumsURL, maxReleaseSumsBytes)
	if err != nil {
		return nil, fmt.Errorf("upgrade: download SHA256SUMS: %w", err)
	}
	sigRaw, err := downloadBoundedBytes(ctx, cli, sigURL, 8<<10)
	if err != nil {
		return nil, fmt.Errorf("upgrade: download SHA256SUMS.ed25519: %w", err)
	}
	// Fail-closed cryptographic verification of SHA256SUMS against embedded Ed25519 public key!
	if err := buildinfo.VerifyChecksumsEd25519(sumsRaw, sigRaw); err != nil {
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	wantSHA, err := lookupAssetSHA256(sumsRaw, assetName)
	if err != nil {
		return nil, err
	}

	archiveRaw, err := downloadBoundedBytes(ctx, cli, archiveURL, maxReleaseArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("upgrade: download %s: %w", assetName, err)
	}
	gotSum := sha256.Sum256(archiveRaw)
	gotSHA := hex.EncodeToString(gotSum[:])
	if !strings.EqualFold(gotSHA, wantSHA) {
		return nil, fmt.Errorf("upgrade: SHA-256 mismatch for %s (got %s, want %s)", assetName, gotSHA, wantSHA)
	}

	wantBinName := "nektar"
	if goos == "windows" {
		wantBinName = "nektar.exe"
	}
	binRaw, err := extractBinaryFromArchive(archiveRaw, assetName, wantBinName)
	if err != nil {
		return nil, err
	}
	if err := atomicReplaceExecutable(destPath, binRaw); err != nil {
		return nil, err
	}
	return &upgradeResult{
		Upgraded:         true,
		PreviousVersion:  curVer,
		InstalledVersion: latestVer,
		AssetName:        assetName,
		ArchiveSHA256:    gotSHA,
		TargetPath:       destPath,
	}, nil
}

func fetchLatestRelease(ctx context.Context, cli *http.Client, apiURL string) (*githubReleaseMeta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "nektar-cli/"+buildinfo.CleanVersion())
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if rErr != nil {
		return nil, rErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release API HTTP %d", resp.StatusCode)
	}
	var meta githubReleaseMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func downloadBoundedBytes(ctx context.Context, cli *http.Client, dlURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "nektar-cli/"+buildinfo.CleanVersion())
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	raw, rErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	_ = resp.Body.Close()
	if rErr != nil {
		return nil, rErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, dlURL)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("download exceeds max %d bytes", maxBytes)
	}
	return raw, nil
}

func lookupAssetSHA256(sumsRaw []byte, assetName string) (string, error) {
	for line := range strings.SplitSeq(string(sumsRaw), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		cand := strings.TrimPrefix(fields[1], "*")
		if cand == assetName {
			sum := strings.ToLower(strings.TrimSpace(fields[0]))
			if len(sum) != 64 {
				return "", fmt.Errorf("upgrade: invalid SHA-256 digest length for %s", assetName)
			}
			if _, err := hex.DecodeString(sum); err != nil {
				return "", fmt.Errorf("upgrade: non-hex SHA-256 digest for %s", assetName)
			}
			return sum, nil
		}
	}
	return "", fmt.Errorf("upgrade: %s missing from SHA256SUMS", assetName)
}

func extractBinaryFromArchive(archiveRaw []byte, assetName, wantBinName string) ([]byte, error) {
	if strings.HasSuffix(assetName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archiveRaw), int64(len(archiveRaw)))
		if err != nil {
			return nil, fmt.Errorf("upgrade: corrupt zip archive: %w", err)
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) != wantBinName || f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			raw, rErr := io.ReadAll(io.LimitReader(rc, maxReleaseArchiveBytes+1))
			_ = rc.Close()
			if rErr != nil {
				return nil, rErr
			}
			if int64(len(raw)) > maxReleaseArchiveBytes || len(raw) == 0 {
				return nil, errors.New("upgrade: invalid extracted binary size")
			}
			return raw, nil
		}
		return nil, fmt.Errorf("upgrade: %s not found inside %s", wantBinName, assetName)
	}

	gz, err := gzip.NewReader(bytes.NewReader(archiveRaw))
	if err != nil {
		return nil, fmt.Errorf("upgrade: corrupt tar.gz archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("upgrade: tar read error: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != wantBinName {
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(tr, maxReleaseArchiveBytes+1))
		if rErr != nil {
			return nil, rErr
		}
		if int64(len(raw)) > maxReleaseArchiveBytes || len(raw) == 0 {
			return nil, errors.New("upgrade: invalid extracted binary size")
		}
		return raw, nil
	}
	return nil, fmt.Errorf("upgrade: %s not found inside %s", wantBinName, assetName)
}

func atomicReplaceExecutable(destPath string, binRaw []byte) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	newPath := destPath + ".new"
	oldPath := destPath + ".old"
	_ = os.Remove(newPath)
	_ = os.Remove(oldPath)
	if err := os.WriteFile(newPath, binRaw, 0o755); err != nil {
		return err
	}
	hadExisting := false
	if _, err := os.Stat(destPath); err == nil {
		hadExisting = true
		if rErr := os.Rename(destPath, oldPath); rErr != nil {
			_ = os.Remove(newPath)
			return fmt.Errorf("upgrade: move existing binary aside: %w", rErr)
		}
	}
	if err := os.Rename(newPath, destPath); err != nil {
		if hadExisting {
			_ = os.Rename(oldPath, destPath)
		}
		_ = os.Remove(newPath)
		return fmt.Errorf("upgrade: activate new binary: %w", err)
	}
	_ = os.Remove(oldPath) // best-effort on Windows if self-replacing
	return nil
}

func parseSemverParts(v string) ([3]int, string, bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(v), "v")
	base, pre, _ := strings.Cut(clean, "-")
	parts := strings.Split(base, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return [3]int{}, "", false
	}
	var out [3]int
	for i := range parts {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return [3]int{}, "", false
		}
		out[i] = n
	}
	return out, pre, true
}

func isNewerSemver(current, candidate string) bool {
	cur, curPre, ok1 := parseSemverParts(current)
	cand, candPre, ok2 := parseSemverParts(candidate)
	if !ok1 || !ok2 {
		return candidate != "" && candidate != current
	}
	for i := range 3 {
		if cand[i] != cur[i] {
			return cand[i] > cur[i]
		}
	}
	// A final release (`0.1.0`) is newer than a pre-release (`0.1.0-rc1`).
	if curPre != "" && candPre == "" {
		return true
	}
	return false
}
