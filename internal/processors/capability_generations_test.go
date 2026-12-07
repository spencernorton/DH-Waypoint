package processors

import (
	"testing"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

func TestComputeCapabilityGenerationsFailClosedAndDecoupled(t *testing.T) {
	base := v1.CapabilityDigests{
		SafetyDigest: "aaaaaaaaaaaaaaaaaaaaaaaa",
		PolicyDigest: "bbbbbbbbbbbbbbbbbbbbbbbb",
		CoreDigest:   "cccccccccccccccccccccccc",
		MMGLDigest:   "dddddddddddddddddddddddd",
	}
	// Initial registration (scopeUnchanged=false) sets all gens & revGen to nextGen.
	s, p, c, m, r := computeCapabilityGenerations(10, [4]int64{0, 0, 0, 0}, 0, v1.CapabilityDigests{}, base, false)
	if s != 10 || p != 10 || c != 10 || m != 10 || r != 10 {
		t.Fatalf("initial gens mismatch: %d %d %d %d %d", s, p, c, m, r)
	}

	// Pure core + MMGL upgrade with unchanged scope + safety & policy preserves safety/policy/revocation!
	coreUp := base
	coreUp.CoreDigest = "eeeeeeeeeeeeeeeeeeeeeeee"
	coreUp.MMGLDigest = "ffffffffffffffffffffffff"
	s, p, c, m, r = computeCapabilityGenerations(11, [4]int64{10, 10, 10, 10}, 10, base, coreUp, true)
	if s != 10 || p != 10 || c != 11 || m != 11 || r != 10 {
		t.Fatalf("expected safety=10 policy=10 core=11 mmgl=11 rev=10, got %d %d %d %d %d", s, p, c, m, r)
	}

	// Scope change (selector/config/mode/policy-capability) MUST revoke ALL generations even if digests match!
	s, p, c, m, r = computeCapabilityGenerations(12, [4]int64{10, 10, 11, 11}, 10, coreUp, coreUp, false)
	if s != 12 || p != 12 || c != 12 || m != 12 || r != 12 {
		t.Fatalf("scope change must bump all gens to 12, got %d %d %d %d %d", s, p, c, m, r)
	}

	// Changing safety_digest MUST bump safety_generation fail-closed!
	safUp := coreUp
	safUp.SafetyDigest = "111111111111111111111111"
	s, p, c, m, r = computeCapabilityGenerations(13, [4]int64{12, 12, 12, 12}, 12, coreUp, safUp, true)
	if s != 13 || p != 12 || c != 12 || m != 12 || r != 13 {
		t.Fatalf("expected safety=13 policy=12 core=12 mmgl=12 rev=12, got %d %d %d %d %d", s, p, c, m, r)
	}

	// Missing digests on incoming manifest MUST fail closed and bump!
	s, p, c, m, r = computeCapabilityGenerations(14, [4]int64{13, 12, 12, 12}, 12, safUp, v1.CapabilityDigests{}, true)
	if s != 14 || p != 14 || c != 14 || m != 14 || r != 14 {
		t.Fatalf("missing digests must bump cap gens to 14, got %d %d %d %d %d", s, p, c, m, r)
	}
}
