package providerhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// VerifierVersion pins the Cosign release bootstrapped into the
	// cache. ROTATION: keep in sync with COSIGN_VERSION plus COSIGN_PIN
	// in website/public/install.sh (same release, same checksums).
	VerifierVersion = "v3.1.6"
	verifierBaseURL = "https://github.com/sigstore/cosign/releases/download"
	// The largest pinned Cosign binary is 192786944 bytes (Windows amd64).
	maxVerifierBytes = 256 << 20
	verifierTimeout  = 5 * time.Minute
)

var verifierPins = map[string]string{
	"linux/amd64":   "318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6",
	"linux/arm64":   "bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334",
	"darwin/amd64":  "a91eebd5824c1d40a2f3fb730a65f470ec0acf99e5c63dc7b79c322eeb9b5549",
	"darwin/arm64":  "0ce6045c42e9f21427b3a8b70d54b130ca35cdd88a38358cc303fc6fec7366ba",
	"windows/amd64": "0a5abb35f16b18266d6f3991cb69f8933c4449c1eafb475ae57bde554b273ddf",
	// No windows/arm64 Cosign build is published; that platform fails
	// closed with "no verifier pin" until Sigstore ships one.
}

// VerifierInstaller persists the pinned Cosign bootstrap into the
// provider cache so runtime verification needs nothing preinstalled.
type VerifierInstaller struct {
	HTTP     *http.Client
	BaseURL  string
	CacheDir string
	// Repair permits replacement of a corrupt verifier only during explicit installation.
	Repair bool
}

// VerifierPath returns the cache location of the pinned verifier.
func VerifierPath(cacheDir string) (string, error) {
	if strings.TrimSpace(cacheDir) == "" {
		var err error
		cacheDir, err = DefaultCacheDir()
		if err != nil {
			return "", err
		}
	}
	key := runtime.GOOS + "/" + runtime.GOARCH
	if _, ok := verifierPins[key]; !ok {
		return "", fmt.Errorf("no verifier pin for platform %s", key)
	}
	name := "cosign-" + VerifierVersion
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(cacheDir, "_verifier", runtime.GOOS+"_"+runtime.GOARCH, name), nil
}

// Ensure downloads and checksum-verifies the pinned verifier unless a
// valid copy is already cached. Every failure fails closed.
func (v *VerifierInstaller) Ensure(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cacheDir := v.CacheDir
	if strings.TrimSpace(cacheDir) == "" {
		var err error
		cacheDir, err = DefaultCacheDir()
		if err != nil {
			return "", err
		}
	}
	path, err := VerifierPath(cacheDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create verifier directory: %w", err)
	}
	release, err := withCacheInstallLock(ctx, path+".lock")
	if err != nil {
		return "", err
	}
	defer release()
	want := verifierPins[runtime.GOOS+"/"+runtime.GOARCH]
	if digestMatches(path, "sha256:"+want) {
		if _, err := v.ensureTrustedRoot(ctx, cacheDir); err != nil {
			return "", err
		}
		return path, nil
	}
	if _, err := os.Lstat(path); err == nil && !v.Repair {
		return "", fmt.Errorf("%w: cached verifier is corrupt; run `magelift providers install` to repair it", ErrChecksumMismatch)
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect cached verifier: %w", err)
	}
	legacy := filepath.Join(filepath.Dir(filepath.Dir(path)), filepath.Base(path))
	if digestMatches(legacy, "sha256:"+want) {
		if _, err := v.ensureTrustedRoot(ctx, cacheDir); err != nil {
			return "", err
		}
		return legacy, nil
	}
	base := strings.TrimSpace(v.BaseURL)
	if base == "" {
		base = verifierBaseURL
	}
	file := "cosign-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	endpoint := strings.TrimRight(base, "/") + "/" + VerifierVersion + "/" + file
	if !isRemoteReference(endpoint) {
		return "", fmt.Errorf("verifier base URL must be HTTPS: %s", base)
	}
	body, err := v.download(ctx, endpoint)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != want {
		return "", fmt.Errorf("%w: verifier bootstrap checksum mismatch", ErrChecksumMismatch)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create verifier directory: %w", err)
	}
	temporary, err := writeTempFile(filepath.Dir(path), ".verifier-*", body, 0o755)
	if err != nil {
		return "", err
	}
	defer os.Remove(temporary)
	if err := os.Rename(temporary, path); err != nil {
		return "", fmt.Errorf("install verifier: %w", err)
	}
	if _, err := v.ensureTrustedRoot(ctx, cacheDir); err != nil {
		return "", err
	}
	return path, nil
}

func (v *VerifierInstaller) client() *http.Client {
	if v.HTTP != nil {
		return v.HTTP
	}
	return &http.Client{Timeout: verifierTimeout}
}

func (v *VerifierInstaller) download(ctx context.Context, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create verifier request: %w", err)
	}
	request.Header.Set("User-Agent", "magelift-verifier-bootstrap")
	response, err := v.client().Do(request)
	if err != nil {
		return nil, fmt.Errorf("download verifier: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download verifier: HTTP %s", response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxVerifierBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read verifier: %w", err)
	}
	if int64(len(body)) > maxVerifierBytes {
		return nil, fmt.Errorf("verifier exceeds %d bytes", maxVerifierBytes)
	}
	return body, nil
}

// errVerifierUnavailable is returned when no cached verifier exists.
var errVerifierUnavailable = errors.New("no cached verifier")

// CachedVerifierPath returns the cached verifier path when a valid copy
// exists, or an error otherwise. It performs no downloads.
func CachedVerifierPath(cacheDir string) (string, error) {
	path, err := VerifierPath(cacheDir)
	if err != nil {
		return "", err
	}
	want, ok := verifierPins[runtime.GOOS+"/"+runtime.GOARCH]
	if ok && digestMatches(path, "sha256:"+want) {
		if trustedRootCorrupt(cacheDir) {
			return "", errVerifierUnavailable
		}
		return path, nil
	}
	// Legacy entries are usable only when their digest matches this platform.
	// Never fall back from a present, damaged platform-specific verifier.
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return "", errVerifierUnavailable
	}
	legacy := filepath.Join(filepath.Dir(filepath.Dir(path)), filepath.Base(path))
	if ok && digestMatches(legacy, "sha256:"+want) {
		if trustedRootCorrupt(cacheDir) {
			return "", errVerifierUnavailable
		}
		return legacy, nil
	}
	return "", errVerifierUnavailable
}
