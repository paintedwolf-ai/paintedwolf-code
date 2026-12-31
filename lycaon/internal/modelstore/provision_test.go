package modelstore

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/testutil"
)

func pinnedBundle(t *testing.T, signed SignedManifest) (ModelPin, []byte) {
	t.Helper()
	raw, err := json.Marshal(signed)
	testutil.FailErr(t, "encode manifest", err)
	m := signed.Manifest
	return ModelPin{m.Model, m.Device, m.Revision, fmt.Sprintf("%x", sha256.Sum256(raw)), manifestSize(m)}, raw
}

func TestPinnedDownloadResumesAndPurges(t *testing.T) {
	s, _, signed := bundleFixture(t)
	pin, raw := pinnedBundle(t, signed)
	const payload = "weights"
	var tries int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "manifest.json":
			_, _ = w.Write(raw)
		case signed.Manifest.Artifact.Name:
			tries++
			if tries == 1 {
				w.Header().Set("Content-Length", "7")
				_, _ = w.Write([]byte(payload[:3]))
				return
			}
			if r.Header.Get("Range") != "bytes=3-" {
				t.Errorf("resume header=%s", r.Header.Get("Range"))
			}
			w.Header().Set("Content-Range", "bytes 3-6/7")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(payload[3:]))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	download := func() error {
		return s.download(t.Context(), modelBucket{base: srv.URL, client: srv.Client(), retry: &httpclient.RetryPolicy{MaxAttempts: 1}}, pin, nil)
	}
	if err := download(); err == nil {
		t.Fatal("short transport accepted")
	}
	testutil.FailErr(t, "resume", download())
	fresh := New(s.Root(), s.signer)
	got, err := fresh.Selection()
	testutil.FailErr(t, "recover selection", err)
	if got != (Selection{BindingPending: true, State: "selected", Model: pin.Model, Device: pin.Device, Revision: pin.Revision}) {
		t.Fatalf("selection %+v", got)
	}
	lease, err := s.AcquireLease(pin.Model, pin.Device, "runtime", 1)
	testutil.FailErr(t, "acquire live revision", err)
	if err := fresh.PurgeAll(); !errors.Is(err, ErrRevisionInUse) {
		t.Fatalf("purge while leased: %v", err)
	}
	lease.Release()
	testutil.FailErr(t, "purge", fresh.PurgeAll())
	testutil.FailErr(t, "repeat purge", s.PurgeAll())
	got, err = s.Selection()
	testutil.FailErr(t, "read opt-out", err)
	if got.State != "opted_out" || s.Verified(signed.Manifest.Artifact.Digest) {
		t.Fatalf("opt-out left %+v or payload", got)
	}
	if _, err := os.Stat(s.RevisionDir(signed.Manifest)); !os.IsNotExist(err) {
		t.Fatalf("purged revision: %v", err)
	}
}

func TestPinnedManifestRejectedBeforePayload(t *testing.T) {
	for _, mode := range []string{"digest", "bytes", "key", "model", "revision", "device", "unknown", "oversize", "http", "pin"} {
		t.Run(mode, func(t *testing.T) {
			s, _, signed := bundleFixture(t)
			if mode == "key" {
				signed.KeyID = "unknown"
			}
			pin, raw := pinnedBundle(t, signed)
			switch mode {
			case "digest":
				pin.ManifestSHA256 = strings.Repeat("0", 64)
			case "bytes":
				pin.TotalBytes++
			case "model":
				pin.Model = "other"
			case "revision":
				pin.Revision = "other"
			case "device":
				pin.Device = "other"
			case "unknown":
				raw = []byte("{}")
				pin.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
			case "oversize":
				raw = make([]byte, maxBundleManifestBytes+1)
			case "pin":
				pin.Model = "../a"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) != "manifest.json" {
					t.Errorf("untrusted payload request %v", r.URL)
				}
				if mode == "http" {
					w.WriteHeader(http.StatusForbidden)
				}
				_, _ = w.Write(raw)
			}))
			defer srv.Close()
			if err := s.download(t.Context(), modelBucket{base: srv.URL, client: srv.Client()}, pin, nil); err == nil {
				t.Fatal("accepted invalid pin or manifest")
			}
		})
	}
}

func writeTarBundle(t *testing.T, dir string, names []string) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "model.pwmodel"))
	testutil.FailErr(t, "create archive", err)
	w := tar.NewWriter(f)
	for _, name := range names {
		raw := []byte("extra")
		if name == "manifest.json" || name == "model.safetensors" {
			raw, err = os.ReadFile(filepath.Join(dir, name))
			testutil.FailErr(t, "read member", err)
		}
		testutil.FailErr(t, "write header", w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(raw))}))
		_, err = w.Write(raw)
		testutil.FailErr(t, "write member", err)
	}
	testutil.FailErr(t, "finish tar", w.Close())
	testutil.FailErr(t, "finish file", f.Close())
	return f.Name()
}

func TestOfflineSelection(t *testing.T) {
	for _, archive := range []bool{false, true} {
		t.Run(fmt.Sprint(archive), func(t *testing.T) {
			s, dir, signed := bundleFixture(t)
			path := dir
			if archive {
				path = writeTarBundle(t, dir, []string{"model.safetensors", "manifest.json"})
			}
			slot, err := BundleSlot(t.Context(), path)
			testutil.FailErr(t, "inspect", err)
			if slot.Model != signed.Manifest.Model {
				t.Fatalf("slot %+v", slot)
			}
			testutil.FailErr(t, "import old bundle", s.ImportBundle(t.Context(), dir, slot))
			selected, err := s.Selection()
			testutil.FailErr(t, "old selection", err)
			if selected.Model != slot.Model {
				t.Fatalf("old selection %+v", selected)
			}
			var done, total int64
			testutil.FailErr(t, "import bundle", s.ImportFromBundlePath(t.Context(), path, slot, func(d, n int64) { done, total = d, n }))
			if done != signed.Manifest.Artifact.Bytes || done != total || s.Status(slot.Model, slot.Device).Previous != nil {
				t.Fatalf("progress %d/%d", done, total)
			}
			if err := s.ImportBundle(t.Context(), dir, slot); err == nil {
				t.Fatal("seed overwrote explicit selection")
			}
			if err := s.ImportFromBundlePath(t.Context(), path, Slot{}, nil); err == nil {
				t.Fatal("accepted wrong tier")
			}
		})
	}
}

func TestRejectUnsafeArchives(t *testing.T) {
	s, dir, signed := bundleFixture(t)
	slot := Slot{Model: signed.Manifest.Model, Device: signed.Manifest.Device}

	// Control: an otherwise identical valid archive imports cleanly.
	controlStore := New(filepath.Join(t.TempDir(), "control-models"), s.signer)
	validArchive := writeTarBundle(t, dir, []string{"manifest.json", "model.safetensors"})
	testutil.FailErr(t, "import valid control archive", controlStore.ImportFromBundlePath(t.Context(), validArchive, slot, nil))

	for _, tc := range []struct {
		name    string
		names   []string
		wantErr string
	}{
		{
			name:    "duplicate_entry",
			names:   []string{"manifest.json", "model.safetensors", "manifest.json"},
			wantErr: "duplicate archive entry",
		},
		{
			name:    "parent_traversal",
			names:   []string{"manifest.json", "model.safetensors", "../model"},
			wantErr: "invalid model archive entry",
		},
		{
			name:    "subdirectory",
			names:   []string{"manifest.json", "model.safetensors", "sub/model"},
			wantErr: "invalid model archive entry",
		},
		{
			name:    "dotfile",
			names:   []string{"manifest.json", "model.safetensors", ".manifest"},
			wantErr: "invalid model archive entry",
		},
		{
			name:    "missing_manifest",
			names:   []string{"model.safetensors"},
			wantErr: "invalid archive member manifest.json",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTarBundle(t, dir, tc.names)
			err := s.ImportFromBundlePath(t.Context(), p, slot, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ImportFromBundlePath(%v) err = %v, want substring %q", tc.names, err, tc.wantErr)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := BundleSlot(ctx, validArchive); !errors.Is(err, context.Canceled) {
		t.Fatalf("inspect canceled archive: %v", err)
	}
}

func TestSelectedRoleWriteRecoversAcrossRestart(t *testing.T) {
	s, dir, signed := bundleFixture(t)
	s.signer = acceptSigner{}
	target := Slot{Model: signed.Manifest.Model, Device: signed.Manifest.Device}
	testutil.FailErr(t, "import selected tier", s.ImportFromBundlePath(t.Context(), dir, target, nil))
	interrupted := errors.New("policy write interrupted")
	if err := s.BindSelectedRoles(func(string) error { return interrupted }); !errors.Is(err, interrupted) {
		t.Fatalf("write error: %v", err)
	}
	restarted := New(s.root, acceptSigner{})
	calls := 0
	bind := func(model string) error {
		calls++
		if model != target.Model {
			t.Fatal("bound another tier")
		}
		return nil
	}
	testutil.FailErr(t, "replay pending selection", restarted.BindSelectedRoles(bind))
	testutil.FailErr(t, "read completed selection", New(s.root, acceptSigner{}).BindSelectedRoles(bind))
	if calls != 1 {
		t.Fatalf("policy writes after restart: %d", calls)
	}
}

func TestResumedPayloadResponse(t *testing.T) {
	for _, mode := range []string{"full", "bad_range", "bad_length", "absent"} {
		t.Run(mode, func(t *testing.T) {
			s, _, signed := bundleFixture(t)
			pin, raw := pinnedBundle(t, signed)
			root, err := s.openRoot()
			testutil.FailErr(t, "open store", err)
			testutil.FailErr(t, "partial directory", root.Mkdir("partials", 0700))
			testutil.FailErr(t, "seed partial", root.WriteFile(filepath.Join("partials", signed.Manifest.Artifact.Digest), []byte("wei"), 0600))
			testutil.FailErr(t, "close store", root.Close())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == "manifest.json" {
					_, _ = w.Write(raw)
					return
				}
				if r.Header.Get("Range") != "bytes=3-" {
					t.Errorf("request range %s", r.Header.Get("Range"))
				}
				switch mode {
				case "full":
					_, _ = w.Write([]byte("weights"))
				case "bad_range":
					w.Header().Set("Content-Range", "bytes 2-6/7")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write([]byte("ights"))
				case "bad_length":
					_, _ = w.Write([]byte("x"))
				case "absent":
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			err = s.download(t.Context(), modelBucket{base: srv.URL, client: srv.Client()}, pin, nil)
			if mode == "full" {
				testutil.FailErr(t, "restart full transfer", err)
			} else if err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}
