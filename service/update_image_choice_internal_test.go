package service

import (
	"strings"
	"testing"
)

// The reported case: an app tracking a stream had its tag replaced by whatever
// fixed version the catalogue named. `develop` is not an omission somebody forgot
// to pin -- it is a choice to follow that stream, and an update pulls it rather
// than re-pinning it to something else.
func TestAnAppTrackingAStreamKeepsIt(t *testing.T) {
	for _, stream := range []string{
		"latest", "develop", "nightly", "edge", "main", "master",
		"stable", "beta", "alpha", "dev", "canary", "rolling",
		"unstable", "testing", "preview", "insiders",
	} {
		local := "linuxserver/qbittorrent:" + stream
		if updateWritesStoreImage(local, "linuxserver/qbittorrent:1.2.3") {
			t.Errorf("%s: an update must not replace a stream with a version", local)
		}
	}
}

func TestWhichImageAnUpdateWrites(t *testing.T) {
	cases := []struct {
		name         string
		local, store string
		write        bool
	}{
		{
			// what an update is for: both name a version, and the catalogue moved
			"version to newer version", "app:1.2.3", "app:1.2.4", true,
		},
		{
			// the reported bug, in one line
			"stream to version", "app:develop", "app:1.2.3", false,
		},
		{
			// a catalogue that floats says nothing about which version to run, so it
			// cannot un-pin somebody who pinned
			"version to stream", "app:1.2.3", "app:latest", false,
		},
		{
			"stream to stream", "app:latest", "app:latest", false,
		},
		{
			// A digest cannot be moved by a pull: `pull app@sha256:abc` returns that
			// same image for ever. Writing the catalogue's reference over it is the
			// ONLY way such an app updates, and leaving it alone freezes it -- which
			// is what an earlier version of this rule did, and what
			// TestDigestPinnedAppComparesByReference caught.
			"a digest can only move by being rewritten", "app@sha256:abc123", "app:1.2.3", true,
		},
		{
			"and the catalogue may pin one", "app:1.2.3", "app@sha256:abc123", true,
		},
		{
			// the catalogue floating still stops it: nothing there says which version
			"a floating catalogue cannot un-pin a digest", "app@sha256:abc123", "app:latest", false,
		},
		{
			// no tag at all means latest, which is a stream
			"bare image is latest", "app", "app:1.2.3", false,
		},
		{
			// the colon here belongs to the port, not to a tag
			"a registry port is not a tag", "registry:5000/app", "registry:5000/app:1.2.3", false,
		},
		{
			"a registry port with real versions", "registry:5000/app:1.2.3", "registry:5000/app:1.2.4", true,
		},
		{
			// CasaOS#292: the owner's own build is not the catalogue's to replace
			"an image from another repository", "local/home-assistant:2026.12.0-pyelftools033", "ghcr.io/home-assistant/home-assistant:2026.12.1", false,
		},
		{
			// Docker Hub's image is under another path than the project's own on ghcr
			"another project's image of the app", "homeassistant/home-assistant:2026.12.1", "ghcr.io/home-assistant/home-assistant:2026.12.1", false,
		},
		{
			// the registry is not the repository: a catalogue that moves one keeps updating
			"a catalogue that moves registry", "linuxserver/x:1.2.3", "lscr.io/linuxserver/x:1.2.4", true,
		},
		{
			"Docker Hub's library path", "nginx:1.25", "ghcr.io/library/nginx:1.26", true,
		},
		{
			// the accepted cost: a private mirror of the store's image is replaced by it
			"a private mirror of the store's image", "registry.local:5000/linuxserver/x:1.2.3", "linuxserver/x:1.2.4", true,
		},
		{
			"Docker Hub written short and long", "acme/app:1.2.3", "docker.io/acme/app:1.2.4", true,
		},
		{
			"a digest in the same repository", "acme/app:1.2.3@sha256:" + strings.Repeat("a", 64), "acme/app:1.2.4", true,
		},
		{
			// the file as written, before its .env is read: the repository is plain
			"a tag from the .env", "acme/app:${TAG}", "acme/app:1.2.4", true,
		},
		{
			// nothing can say which repository this is, so it is updated as before
			"a registry from the .env", "${REGISTRY}/acme/app:1.2.3", "acme/app:1.2.4", true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := updateWritesStoreImage(c.local, c.store); got != c.write {
				t.Fatalf("local=%q store=%q: want write=%v, got %v", c.local, c.store, c.write, got)
			}
		})
	}
}

// The write and the decision to offer an update at all both read this. When they
// disagreed, the dashboard badged an app whose file the update then left exactly
// as it was, so the badge came back for ever -- which is why both call sites now
// pass both references.
//
// The rule is "both are fixed", so it reads the same whichever way round a caller
// passes them. That is worth pinning: it is what makes a call site that swaps its
// arguments harmless rather than silently inverting the answer for exactly the
// case this fixes.
func TestTheRuleReadsTheSameWhicheverWayRound(t *testing.T) {
	pairs := [][2]string{
		{"app:develop", "app:1.2.3"},
		{"app:1.2.3", "app:1.2.4"},
		{"app:latest", "app:1.2.3"},
		{"app@sha256:abc123", "app:1.2.3"},
		{"app@sha256:abc123", "app:latest"},
		{"local/home-assistant:2026.12.0-pyelftools033", "ghcr.io/home-assistant/home-assistant:2026.12.1"},
	}

	for _, p := range pairs {
		if updateWritesStoreImage(p[0], p[1]) != updateWritesStoreImage(p[1], p[0]) {
			t.Errorf("%q and %q answer differently depending on the order", p[0], p[1])
		}
	}
}
