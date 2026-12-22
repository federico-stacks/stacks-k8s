package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cylewitruk-stacks/stacks-k8s/libs/stacks/identity"
)

// explicitVersion returns an explicitly supplied clarityVersion; nil means omitted.
func explicitVersion(v byte) *byte { return &v }

func TestPublicationFollowsTheActiveEpoch(t *testing.T) {
	for _, tc := range []struct {
		epoch     string
		requested *byte
		want      publication
	}{
		// The omitted default, Clarity 4, is accepted from epoch 3.3.
		{"Epoch33", nil, publication{"Epoch33", publicationVersioned, 4}},
		{"Epoch34", nil, publication{"Epoch34", publicationVersioned, 4}},
		{"Epoch40", nil, publication{"Epoch40", publicationVersioned, 4}},
		// Each epoch's newest accepted version (Core's epoch default).
		{"Epoch21", explicitVersion(2), publication{"Epoch21", publicationVersioned, 2}},
		{"Epoch25", explicitVersion(2), publication{"Epoch25", publicationVersioned, 2}},
		{"Epoch30", explicitVersion(3), publication{"Epoch30", publicationVersioned, 3}},
		{"Epoch32", explicitVersion(3), publication{"Epoch32", publicationVersioned, 3}},
		{"Epoch33", explicitVersion(4), publication{"Epoch33", publicationVersioned, 4}},
		{"Epoch34", explicitVersion(5), publication{"Epoch34", publicationVersioned, 5}},
		{"Epoch40", explicitVersion(6), publication{"Epoch40", publicationVersioned, 6}},
		{"Epoch40", explicitVersion(1), publication{"Epoch40", publicationVersioned, 1}},
		{"Epoch41", nil, publication{"Epoch41", publicationUnversioned, 7}},
	} {
		got, err := resolvePublication(tc.epoch, tc.requested)
		if err != nil || got != tc.want {
			t.Fatalf("%s/%v: got %+v, %v; want %+v", tc.epoch, tc.requested, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		epoch     string
		requested *byte
		reason    string
	}{
		// Every explicit version, zero included, is refused from 4.1.
		{"Epoch41", explicitVersion(0), "clarityVersion 0 cannot be pinned in Epoch41"},
		{"Epoch41", explicitVersion(4), "clarityVersion 4 cannot be pinned in Epoch41"},
		{"Epoch41", explicitVersion(7), "clarityVersion 7 cannot be pinned in Epoch41"},
		// Versions newer than the epoch supports, the omitted default included.
		{"Epoch21", nil, "clarity 4 is newer than Epoch21 supports: Core accepts up to Clarity 2"},
		{"Epoch25", explicitVersion(3), "clarity 3 is newer than Epoch25 supports: Core accepts up to Clarity 2"},
		{"Epoch32", nil, "clarity 4 is newer than Epoch32 supports: Core accepts up to Clarity 3"},
		{"Epoch33", explicitVersion(5), "clarity 5 is newer than Epoch33 supports: Core accepts up to Clarity 4"},
		{"Epoch34", explicitVersion(6), "clarity 6 is newer than Epoch34 supports: Core accepts up to Clarity 5"},
		// Core rejects versioned publications before epoch 2.1.
		{"Epoch10", nil, "unsupported active epoch"},
		{"Epoch20", nil, "unsupported active epoch"},
		{"Epoch2_05", explicitVersion(1), "unsupported active epoch"},
		{"Epoch42", nil, "unsupported active epoch"},
		{"", nil, "unsupported active epoch"},
	} {
		if _, err := resolvePublication(
			tc.epoch,
			tc.requested,
		); err == nil ||
			!strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("%s/%v: got %v, want %q", tc.epoch, tc.requested, err, tc.reason)
		}
	}
}

func TestDeploymentClarityVersionDistinguishesOmissionFromZero(t *testing.T) {
	deployment := submitRequest{
		Endpoint: "http://127.0.0.1:20443", PrivateKey: "01", Sender: "ST000000000000000000002AMW42H",
		FeeMicroSTX: 1000, Contract: "hello", ContractSource: "(ok true)", TimeoutSeconds: 5,
	}
	for _, tc := range []struct {
		requested *byte
		valid     bool
	}{
		{nil, true},
		{explicitVersion(0), false},
		{explicitVersion(1), true},
		{explicitVersion(4), true},
		{explicitVersion(6), true},
		{explicitVersion(7), false},
		{explicitVersion(255), false},
	} {
		deployment.ClarityVersion = tc.requested
		if err := validateSubmitRequest(deployment); (err == nil) != tc.valid {
			t.Fatalf("clarityVersion %v: valid=%t, got %v", tc.requested, tc.valid, err)
		}
	}
	// JSON decoding keeps an explicit zero distinct from an omitted field.
	for body, want := range map[string]*byte{
		`{}`:                   nil,
		`{"clarityVersion":0}`: explicitVersion(0),
		`{"clarityVersion":4}`: explicitVersion(4),
	} {
		var decoded submitRequest
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatal(err)
		}
		if (decoded.ClarityVersion == nil) != (want == nil) || want != nil && *decoded.ClarityVersion != *want {
			t.Fatalf("%s decoded as %v", body, decoded.ClarityVersion)
		}
	}
}

func TestSubmitRejectsPinnedDeploymentFromEpochFourOneBeforeSending(t *testing.T) {
	key := strings.Repeat("0", 63) + "1"
	public, err := identity.FromPrivate(key)
	if err != nil {
		t.Fatal(err)
	}
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			posts++
			http.Error(w, "unexpected submission", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/v2/accounts/"):
			_, _ = io.WriteString(w, `{"nonce":0,"balance":"0x10","locked":"0x0","unlock_height":0}`)
		case r.URL.Path == "/v2/pox":
			_, _ = fmt.Fprint(w, `{"current_burnchain_block_height":230,"epochs":[`+
				`{"epoch_id":"Epoch40","start_height":182,"end_height":200},`+
				`{"epoch_id":"Epoch41","start_height":200,"end_height":18446744073709551615}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for requested, reason := range map[byte]string{
		4: "clarityVersion 4 cannot be pinned in Epoch41",
		6: "clarityVersion 6 cannot be pinned in Epoch41",
		0: "clarityVersion must be 1 through 6",
	} {
		request := submitRequest{
			Endpoint: server.URL, PrivateKey: key, Sender: public.Address, FeeMicroSTX: 1000,
			Contract: "hello", ContractSource: "(define-public (hello) (ok true))",
			ClarityVersion: explicitVersion(requested), TimeoutSeconds: 5,
		}
		err = submit(context.Background(), request, json.NewEncoder(io.Discard))
		if err == nil || !strings.Contains(err.Error(), reason) || posts != 0 {
			t.Fatalf("clarityVersion %d in 4.1: %v, %d submissions", requested, err, posts)
		}
	}
}
