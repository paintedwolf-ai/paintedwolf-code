package curl

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCurlPostResponseJarRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		args []string
	}{
		{"cookie persistence", policycode.HttpRequestCookieJarFailed.String(), []string{"--managed-cookie-jar", "fixture"}},
		{"token persistence", policycode.HttpRequestTokenJarFailed.String(), []string{"--managed-token-jar", "fixture", "--capture-token", "session=header:X-Receipt"}},
		{"token capture", policycode.HttpRequestTokenCaptureFailed.String(), []string{"--managed-token-jar", "fixture", "--capture-token", "session=header:X-Absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.tc.Identity.ProjectID = testdbseed.DefaultProjectID
			db := testdbfixture.Open(t, "jars.db")
			testdbseed.InsertSession(t, db, h.tc.Identity.SessionID, h.tc.Identity.ProjectID)
			values := credentialstoretest.Open(t, credentialstore.Slot{Path: filepath.Join(t.TempDir(), credentialstore.VaultBasename), Namespace: credentialstore.NamespaceManagedSecrets, Context: "curl settlement"}, func(string) bool { return true })
			service := secretcap.NewWithStore(db, values, nil)
			h.owners.HTTP.Secrets, h.owners.HTTP.Jars = service, service.Jars
			var received atomic.Int32
			srv := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) {
				received.Add(1)
				if tc.code != policycode.HttpRequestTokenCaptureFailed.String() {
					if err := db.Close(); err != nil {
						t.Error("fixture store close failed")
					}
				}
				http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "ordinary", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
				w.Header().Set("X-Receipt", "ordinary")
				w.WriteHeader(http.StatusCreated)
			})
			got := h.curl(t.Context(), append(tc.args, "--data-binary", "0123456789", srv.URL)...)
			sum := sha256.Sum256([]byte("0123456789"))
			t.Logf("requests=%d exit=%d terminal=%s stop=%q effect=%s", received.Load(), got.result.Status, got.result.Terminal, got.result.StopCode, got.result.EffectCertainty)
			if received.Load() != 1 || got.result.Status != 2 || got.result.Terminal != toolcontract.ProducerRefused || got.result.StopCode.String() != tc.code || got.result.EffectCertainty != toolcontract.EffectCompleted || !strings.Contains(got.stderr, tc.code) {
				t.Error("curl lost the completed exchange or its typed settlement refusal")
			}
			if got.transfer.SentBytes != 10 || !strings.Contains(got.evidence.EvidenceRef, "sent:sha256:"+hex.EncodeToString(sum[:])) || !strings.Contains(got.evidence.EvidenceRef, "received:sha256:") {
				t.Errorf("the evidence lost what was sent and received: %+v %q", got.transfer, got.evidence.EvidenceRef)
			}
		})
	}
}
