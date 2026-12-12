package docker

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"gotest.tools/v3/assert"
)

// redis:latest as njmike73 saw it (CasaOS#310): the index moved because its riscv64 image did,
// while linux/amd64 kept the same manifest. Each index carries an attestation for its images.
const (
	amd64Manifest = "sha256:4c66dca3c1a2aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	riscvManifest = "sha256:c30206558c21aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

const redisIndex = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111", "size": 500,
     "platform": {"architecture": "unknown", "os": "unknown"},
     "annotations": {"vnd.docker.reference.digest": "` + amd64Manifest + `", "vnd.docker.reference.type": "attestation-manifest"}},
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "` + amd64Manifest + `", "size": 1000,
     "platform": {"architecture": "amd64", "os": "linux"}},
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "` + riscvManifest + `", "size": 1000,
     "platform": {"architecture": "riscv64", "os": "linux"}}
  ]
}`

const singleManifest = `{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "config": {}, "layers": []}`

// aRegistry answers GET /v2/acme/app/manifests/<digest> with what it holds under that digest,
// and records the requests.
func aRegistry(t *testing.T, held map[string][2]string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	asked := []*http.Request{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r)
		reference := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		answer, ok := held[reference]
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", answer[0])
		w.Header().Set(ContentDigestHeader, reference)
		_, _ = w.Write([]byte(answer[1]))
	}))
	t.Cleanup(server.Close)

	return server, &asked
}

func TestTheManifestOfAnIndexForAPlatform(t *testing.T) {
	index := digest.FromString(redisIndex).String()
	single := digest.FromString(singleManifest).String()
	server, asked := aRegistry(t, map[string][2]string{
		index:  {v1.MediaTypeImageIndex, redisIndex},
		single: {v1.MediaTypeImageManifest, singleManifest},
		// served under a digest that is not its own
		"sha256:2222222222222222222222222222222222222222222222222222222222222222": {v1.MediaTypeImageIndex, redisIndex},
	})
	url := server.URL + "/v2/acme/app/manifests/latest"
	amd64 := v1.Platform{OS: "linux", Architecture: "amd64"}

	got, err := getPlatformManifest(url, "Bearer t", index, amd64)
	assert.NilError(t, err)
	assert.Equal(t, got, amd64Manifest)
	// asked by the digest the HEAD gave, not by the tag, which may have moved since
	assert.Equal(t, (*asked)[0].URL.Path, "/v2/acme/app/manifests/"+index)
	assert.Equal(t, (*asked)[0].Header.Get("Authorization"), "Bearer t")

	got, err = getPlatformManifest(url, "Bearer t", index, v1.Platform{OS: "linux", Architecture: "riscv64"})
	assert.NilError(t, err)
	assert.Equal(t, got, riscvManifest)

	// one image, no index: the digest names the manifest itself
	got, err = getPlatformManifest(url, "Bearer t", single, amd64)
	assert.NilError(t, err)
	assert.Equal(t, got, single)

	// never an attestation, never another platform: no answer
	_, err = getPlatformManifest(url, "Bearer t", index, v1.Platform{OS: "linux", Architecture: "arm64"})
	assert.ErrorContains(t, err, "linux/arm64")

	_, err = getPlatformManifest(url, "Bearer t", "sha256:2222222222222222222222222222222222222222222222222222222222222222", amd64)
	assert.ErrorContains(t, err, "not the content of")

	_, err = getPlatformManifest(url, "Bearer t", "sha256:3333333333333333333333333333333333333333333333333333333333333333", amd64)
	assert.ErrorContains(t, err, "404")
}
