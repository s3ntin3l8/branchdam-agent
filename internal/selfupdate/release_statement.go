package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	su "github.com/creativeprojects/go-selfupdate"
)

// releaseArchiveName is the exact name release-binaries.yml gives the
// self-update archive of tag for one platform. The name is what puts the
// version inside the signed SHA256SUMS.txt, so it must stay identical to the
// workflow's (pinned by release_statement_workflow_test.go).
func releaseArchiveName(tag, goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return "branchdam-agent-" + tag + "-" + goos + "-" + goarch + ext
}

// verifyReleaseStatement returns the SHA-256 the release's signed
// SHA256SUMS.txt gives for this platform's archive of release.Version().
//
// release.Version() comes from the release's tag, which nothing signs, and a
// valid signature on an archive says who built it, not which version it is.
// SHA256SUMS.txt is signed by the same workflow and lists every archive under
// a name carrying its version, so it is the signed statement both are held
// to. A missing statement is refused: every release since v1.9.0 that has an
// archive to offer has one.
func verifyReleaseStatement(ctx context.Context, release *su.Release) ([sha256.Size]byte, error) {
	var none [sha256.Size]byte
	name := releaseArchiveName("v"+release.Version(), release.OS, release.Arch)
	if release.AssetName != name {
		return none, fmt.Errorf("%w: release %s offers %q, want %q", ErrReleaseVersionMismatch, release.Version(), release.AssetName, name)
	}

	sums, err := fetchAttestation(ctx, release.ValidationAssetURL)
	if err != nil {
		return none, fmt.Errorf("%w: %s: %w", ErrSigstoreAttestationDownload, ChecksumAsset, err)
	}
	if sums == nil {
		return none, fmt.Errorf("%w: %s", ErrSigstoreAttestationMissing, ChecksumAsset)
	}
	cache := newAttestCache()
	if err := sigstorePreflight(ctx, []assetAttestation{{Name: ChecksumAsset, URL: release.ValidationAssetURL}}, cache); err != nil {
		return none, err
	}
	sig, cert, _ := cache.lookup(ChecksumAsset)
	if err := sigstoreVerify(sums, sig, cert); err != nil {
		return none, fmt.Errorf("%s: %w", ChecksumAsset, err)
	}
	return statedDigest(sums, name)
}

// statedDigest returns the digest sums (sha256sum output) lists for exactly
// name.
func statedDigest(sums []byte, name string) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	for _, line := range strings.Split(string(sums), "\n") {
		sum, file, ok := strings.Cut(strings.TrimSpace(line), " ")
		// The second separator character is sha256sum's text/binary marker.
		if !ok || (file != " "+name && file != "*"+name) {
			continue
		}
		b, err := hex.DecodeString(sum)
		if err != nil || len(b) != sha256.Size {
			return digest, fmt.Errorf("%w: malformed %s entry for %s", ErrReleaseVersionMismatch, ChecksumAsset, name)
		}
		copy(digest[:], b)
		return digest, nil
	}
	return digest, fmt.Errorf("%w: signed %s does not list %s", ErrReleaseVersionMismatch, ChecksumAsset, name)
}
