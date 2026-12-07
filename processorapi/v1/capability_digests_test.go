package v1

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestIdentityCapabilityDigestsOmitZeroAndStrictDecode(t *testing.T) {
	legacy := Identity{
		ID:             "synthetic-proc",
		Version:        "1.0.0",
		ModelVersion:   "v3",
		PolicyVersion:  "p1",
		ArtifactDigest: strings.Repeat("a", 64),
	}
	rawLegacy, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawLegacy), "capability_digests") {
		t.Fatalf("zero CapabilityDigests must be omitted from JSON, got: %s", string(rawLegacy))
	}

	gen4 := legacy
	gen4.CapabilityDigests = CapabilityDigests{
		SafetyDigest: "0123456789abcdef01234567",
		PolicyDigest: "fedcba9876543210fedcba98",
		CoreDigest:   "abcdef0123456789abcdef01",
		MMGLDigest:   "11223344556677889900aabb",
	}
	if err := gen4.Validate(); err != nil {
		t.Fatalf("expected valid capability digests, got: %v", err)
	}
	rawGen4, err := json.Marshal(gen4)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Identity
	dec := json.NewDecoder(bytes.NewReader(rawGen4))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("strict decode failed: %v", err)
	}
	if decoded != gen4 {
		t.Fatalf("value equality mismatch: got %+v want %+v", decoded, gen4)
	}

	bad := gen4
	bad.CapabilityDigests.SafetyDigest = "NOT_HEX!"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid capability digest error")
	}
}
