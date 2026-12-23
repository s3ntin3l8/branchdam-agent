package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	su "github.com/creativeprojects/go-selfupdate"
)

// fakeRelease is an in-memory GitHub release: a tag plus named assets. It
// serves go-selfupdate as its Source (and the one SourceRelease in it), and
// the same bytes over HTTP for the sidecar fetches Apply makes itself.
type fakeRelease struct {
	tag    string
	names  []string
	assets map[string][]byte
	// viaSource overrides what go-selfupdate's own download of an asset
	// returns, when that must differ from the bytes served over HTTP.
	viaSource map[string][]byte
	url       string
}

func (r *fakeRelease) add(name string, body []byte) {
	if _, ok := r.assets[name]; !ok {
		r.names = append(r.names, name)
	}
	r.assets[name] = body
}

func (r *fakeRelease) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, ok := r.assets[strings.TrimPrefix(req.URL.Path, "/")]
	if !ok {
		http.NotFound(w, req)
		return
	}
	_, _ = w.Write(body)
}

func (r *fakeRelease) ListReleases(context.Context, su.Repository) ([]su.SourceRelease, error) {
	return []su.SourceRelease{r}, nil
}

func (r *fakeRelease) DownloadReleaseAsset(_ context.Context, _ *su.Release, id int64) (io.ReadCloser, error) {
	body, ok := r.viaSource[r.names[id]]
	if !ok {
		body = r.assets[r.names[id]]
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

func (r *fakeRelease) GetID() int64              { return 1 }
func (r *fakeRelease) GetTagName() string        { return r.tag }
func (r *fakeRelease) GetDraft() bool            { return false }
func (r *fakeRelease) GetPrerelease() bool       { return false }
func (r *fakeRelease) GetPublishedAt() time.Time { return time.Time{} }
func (r *fakeRelease) GetReleaseNotes() string   { return "" }
func (r *fakeRelease) GetName() string           { return r.tag }
func (r *fakeRelease) GetURL() string            { return r.url }
func (r *fakeRelease) GetAssets() []su.SourceAsset {
	var out []su.SourceAsset
	for i, name := range r.names {
		out = append(out, fakeAsset{id: int64(i), name: name, url: r.url + "/" + name})
	}
	return out
}

type fakeAsset struct {
	id        int64
	name, url string
}

func (a fakeAsset) GetID() int64                  { return a.id }
func (a fakeAsset) GetName() string               { return a.name }
func (a fakeAsset) GetSize() int                  { return 0 }
func (a fakeAsset) GetBrowserDownloadURL() string { return a.url }

// releaseSigner signs assets with a leaf that satisfies the production
// identity policy, chained to a test CA installed as the trusted root.
type releaseSigner struct {
	leaf *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newReleaseSigner(t *testing.T) releaseSigner {
	t.Helper()
	return newReleaseSignerAt(t, "refs/heads/main")
}

// newReleaseSignerAt signs as a release workflow run at ref.
func newReleaseSignerAt(t *testing.T, ref string) releaseSigner {
	t.Helper()
	ca, caPriv := testCAKeypair(t, "release statement CA")
	withTestTrustedRoot(t, ca)
	leaf, key := signLeafAtRef(t, ca, caPriv, "release statement leaf", ref)
	return releaseSigner{leaf: leaf, key: key}
}

func (s releaseSigner) addSigned(t *testing.T, r *fakeRelease, name string, body []byte) {
	t.Helper()
	r.add(name, body)
	r.add(name+sigSuffix, encodeSigBase64(t, signECDSAP256SHA256(t, s.key, body)))
	r.add(name+certSuffix, encodeCertPEM(t, s.leaf))
}

func agentArchive(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "branchdam-agent", Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func archiveName(stamp string) string {
	return fmt.Sprintf("branchdam-agent-%s-%s-%s.tar.gz", stamp, runtime.GOOS, runtime.GOARCH)
}

func sumsLine(name string, body []byte) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256(body), name)
}

// signedRelease builds what release-binaries.yml produces for stamp (its
// RELEASE_VERSION), published under tag.
func signedRelease(t *testing.T, s releaseSigner, tag, stamp string) *fakeRelease {
	t.Helper()
	r := &fakeRelease{tag: tag, assets: map[string][]byte{}}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	archive := agentArchive(t, "agent "+stamp)
	s.addSigned(t, r, archiveName(stamp), archive)
	s.addSigned(t, r, ChecksumAsset, []byte(sumsLine(archiveName(stamp), archive)))
	return r
}

func applyFrom(t *testing.T, r *fakeRelease) (InstallLayout, ApplyResult, error) {
	t.Helper()
	layout := InstallLayout{Primary: filepath.Join(t.TempDir(), "branchdam-agent")}
	if err := os.WriteFile(layout.Primary, []byte("installed"), 0o755); err != nil {
		t.Fatal(err)
	}
	u, err := newUpdater("s3ntin3l8/branchdam-agent", r)
	if err != nil {
		t.Fatal(err)
	}
	res, err := u.Apply(context.Background(), "1.5.0", layout)
	return layout, res, err
}

func assertPrimary(t *testing.T, layout InstallLayout, want string) {
	t.Helper()
	got, err := os.ReadFile(layout.Primary)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("installed binary = %q, want %q", got, want)
	}
}

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a .tar.gz; Windows releases are .zip")
	}
}

func TestApplyInstallsReleaseWhoseSignedVersionMatches(t *testing.T) {
	skipOnWindows(t)
	r := signedRelease(t, newReleaseSigner(t), "v2.0.0", "v2.0.0")

	layout, res, err := applyFrom(t, r)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.Version != "2.0.0" {
		t.Errorf("applied version = %q, want 2.0.0", res.Version)
	}
	assertPrimary(t, layout, "agent v2.0.0")

	// Rollback restores the local older version and needs no statement.
	if v, err := Rollback(layout); err != nil || v != "1.5.0" {
		t.Fatalf("Rollback() = (%q, %v), want 1.5.0", v, err)
	}
	assertPrimary(t, layout, "installed")
}

// TestApplyRequiresSignedVersionStatement: every case is refused with nothing
// swapped and no rollback advertised.
func TestApplyRequiresSignedVersionStatement(t *testing.T) {
	skipOnWindows(t)
	s := newReleaseSigner(t)
	const tag = "v2.0.0"
	wanted := archiveName(tag)

	cases := []struct {
		name  string
		build func(t *testing.T) *fakeRelease
		want  error
	}{
		{"signed set states an older version", func(t *testing.T) *fakeRelease {
			return signedRelease(t, s, tag, "v1.0.0")
		}, ErrReleaseVersionMismatch},
		{"signed candidate with a placeholder version", func(t *testing.T) *fakeRelease {
			return signedRelease(t, s, tag, "manual-test")
		}, ErrReleaseVersionMismatch},
		{"asset name states the version but the signed statement does not", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, "v1.0.0")
			old := archiveName("v1.0.0")
			for i, name := range r.names {
				if strings.HasPrefix(name, old) {
					renamed := wanted + strings.TrimPrefix(name, old)
					r.names[i], r.assets[renamed] = renamed, r.assets[name]
					delete(r.assets, name)
				}
			}
			return r
		}, ErrReleaseVersionMismatch},
		{"signed statement lists another digest for this version", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, tag)
			// go-selfupdate's own checksum step still sees a matching file.
			r.viaSource = map[string][]byte{ChecksumAsset: r.assets[ChecksumAsset]}
			s.addSigned(t, r, ChecksumAsset, []byte(sumsLine(wanted, []byte("other build"))))
			return r
		}, ErrReleaseVersionMismatch},
		{"statement edited after signing", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, tag)
			r.add(ChecksumAsset, append(r.assets[ChecksumAsset], []byte(sumsLine("extra", nil))...))
			return r
		}, ErrSigstoreVerificationFailed},
		{"statement signature missing", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, tag)
			delete(r.assets, ChecksumAsset+sigSuffix)
			return r
		}, ErrSigstoreAttestationMissing},
		{"statement certificate missing", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, tag)
			delete(r.assets, ChecksumAsset+certSuffix)
			return r
		}, ErrSigstoreAttestationMissing},
		{"statement missing", func(t *testing.T) *fakeRelease {
			r := signedRelease(t, s, tag, tag)
			delete(r.assets, ChecksumAsset)
			return r
		}, ErrSigstoreAttestationMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layout, _, err := applyFrom(t, tc.build(t))
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			assertPrimary(t, layout, "installed")
			if HasRollback(layout) {
				t.Error("a refused update must not advertise a rollback")
			}
		})
	}
}

func TestReleaseStatementDigest(t *testing.T) {
	body := []byte("archive")
	name := "branchdam-agent-v2.0.0-linux-amd64.tar.gz"
	want := sha256.Sum256(body)

	for _, sums := range []string{
		sumsLine("other", nil) + sumsLine(name, body),
		fmt.Sprintf("%x *%s\r\n", want, name), // sha256sum binary mode, CRLF
	} {
		if got, err := statedDigest([]byte(sums), name); err != nil || got != want {
			t.Errorf("statedDigest(%q) = (%x, %v), want %x", sums, got, err, want)
		}
	}
	for _, sums := range []string{
		"",
		sumsLine(name+".sig", body),
		sumsLine("x-"+name, body),
		"zz  " + name + "\n",
		"abcd  " + name + "\n",
	} {
		if _, err := statedDigest([]byte(sums), name); !errors.Is(err, ErrReleaseVersionMismatch) {
			t.Errorf("statedDigest(%q) err = %v, want ErrReleaseVersionMismatch", sums, err)
		}
	}
}

// TestApplyAcceptsOnlyReleaseRefs: a release is signed on main (chained from
// release-please.yml) or, for a direct dispatch, on its version tag. A
// signature from any other ref is refused with nothing swapped.
func TestApplyAcceptsOnlyReleaseRefs(t *testing.T) {
	skipOnWindows(t)
	cases := []struct {
		ref string
		ok  bool
	}{
		{"refs/heads/main", true},
		{"refs/tags/v2.0.0", true},
		{"refs/heads/feature", false},
		{"refs/heads/main-2", false},
		{"refs/heads/x/refs/heads/main", false},
		{"refs/heads/v2.0.0", false},
		{"refs/tags/main", false},
		{"refs/tags/v2.0.0-rc1", false},
		{"refs/pull/1/merge", false},
	}
	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			layout, _, err := applyFrom(t, signedRelease(t, newReleaseSignerAt(t, tc.ref), "v2.0.0", "v2.0.0"))
			if tc.ok {
				if err != nil {
					t.Fatalf("Apply: %v", err)
				}
				assertPrimary(t, layout, "agent v2.0.0")
				return
			}
			if !errors.Is(err, ErrSigstoreVerificationFailed) {
				t.Errorf("err = %v, want %v", err, ErrSigstoreVerificationFailed)
			}
			assertPrimary(t, layout, "installed")
			if HasRollback(layout) {
				t.Error("a refused update must not advertise a rollback")
			}
		})
	}
}
