/*
credit: https://github.com/containrrr/watchtower
*/
package docker

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/containerd/platforms"
	"github.com/docker/distribution/manifest"
	"github.com/docker/distribution/manifest/manifestlist"
	"github.com/docker/distribution/manifest/schema1"
	"github.com/docker/distribution/manifest/schema2"
	godigest "github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// RegistryCredentials is a credential pair used for basic auth
type RegistryCredentials struct {
	Username string
	Password string // usually a token rather than an actual password
}

// ContentDigestHeader is the key for the key-value pair containing the digest header
const ContentDigestHeader = "Docker-Content-Digest"

// RegistryDigest is the digest the registry publishes for an image reference right
// now.
//
// Exposed on its own because a caller holding several local digests -- one per
// running container of a service, say -- has to compare each of them against the
// registry, and a yes/no about one set of digests cannot say which of them matched.
func RegistryDigest(imageName string) (string, error) {
	// read before the request it classifies: a login removed meanwhile must not turn a refusal of
	// it into "not published"; a login that cannot be read is not "none"
	auth, authErr := loginOf(imageName)
	anonymous := auth == "" && authErr == nil

	// the request carries the login just read, not one read again
	token, url, err := tokenAndURLWith(imageName, auth)
	if err != nil {
		return "", err
	}

	digest, err := GetDigest(url, token)
	return digest, notPublishedOr(err, anonymous)
}

// ErrNotPublished is a registry's answer that it has no such image, or none it shows a box that
// holds no credentials for it (CasaOS#322): Docker Hub answers 401 for a repository that does not
// exist, GHCR 403, both 404 for a tag that does not. That is an answer, not a registry that could
// not be reached: a tag made on this box is in no registry at all.
var ErrNotPublished = errors.New("the registry does not publish it")

// RegistryStatusError is a registry that answered a manifest HEAD with another status than 200.
type RegistryStatusError struct {
	Status string // "401 Unauthorized"
	Code   int
	Auth   string // its www-authenticate header
}

func (e *RegistryStatusError) Error() string {
	return fmt.Sprintf("registry responded to head request with %q, auth: %q", e.Status, e.Auth)
}

// notPublishedOr is err, or ErrNotPublished when err is the registry saying it has no such image
// for this box. anonymous: the request carried no credentials of the box's.
func notPublishedOr(err error, anonymous bool) error {
	var status *RegistryStatusError
	if !errors.As(err, &status) {
		return err // never answered: not evidence of anything
	}

	switch status.Code {
	case http.StatusNotFound:
	case http.StatusUnauthorized, http.StatusForbidden:
		// refused while this box holds credentials for it: a login that stopped working, and the
		// image may well have moved behind it
		if !anonymous {
			return err
		}
	default:
		return err // 429, 5xx: the registry could not say
	}

	return fmt.Errorf("%w (%s)", ErrNotPublished, status.Status)
}

// ContainsDigest reports whether a local image's RepoDigests include one digest.
// RepoDigests read `repo@sha256:...`; an entry without the `@` is not one and is
// skipped rather than indexed into.
func ContainsDigest(repoDigests []string, digest string) bool {
	for _, dig := range repoDigests {
		if _, localDigest, found := strings.Cut(dig, "@"); found && localDigest == digest {
			return true
		}
	}

	return false
}

// platformManifests keeps what PlatformManifest found: a digest names its content forever, and a
// manifest GET counts against Docker Hub's pull limit where the HEAD of the check does not.
var platformManifests sync.Map

// PlatformManifest is the digest of the manifest a registry publishes under digest for one
// platform: the platform's entry when digest names an index, digest itself when it names one
// image (CasaOS#310). An index pushed again for another platform keeps the same manifest for
// this one, and that is no update for a box on it.
func PlatformManifest(imageName, digest string, platform v1.Platform) (string, error) {
	key := digest + " " + platforms.Format(platform)
	if known, ok := platformManifests.Load(key); ok {
		return known.(string), nil
	}

	token, url, err := tokenAndURL(imageName)
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", errors.New("could not fetch token")
	}
	found, err := getPlatformManifest(url, token, digest, platform)
	if err != nil {
		return "", err
	}
	platformManifests.Store(key, found)

	return found, nil
}

// getPlatformManifest is PlatformManifest asked of the registry, url being the tag's manifest URL.
func getPlatformManifest(url, token, digest string, platform v1.Platform) (string, error) {
	// by digest: the tag may have moved since the HEAD that gave it
	url = url[:strings.LastIndex(url, "/")+1] + digest
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Add("Authorization", token)
	for _, accepted := range []string{manifestlist.MediaTypeManifestList, v1.MediaTypeImageIndex, schema2.MediaTypeManifest, v1.MediaTypeImageManifest} {
		req.Header.Add("Accept", accepted)
	}

	res, err := httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry responded to the manifest request with %q", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if godigest.FromBytes(body).String() != digest {
		return "", fmt.Errorf("what the registry sent is not the content of %s", digest)
	}

	var index v1.Index
	if err := json.Unmarshal(body, &index); err != nil {
		return "", fmt.Errorf("not a manifest content: %w", err)
	}
	mediaType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if index.MediaType != "" {
		mediaType = index.MediaType
	}
	switch strings.TrimSpace(mediaType) {
	case schema2.MediaTypeManifest, v1.MediaTypeImageManifest:
		return digest, nil
	case manifestlist.MediaTypeManifestList, v1.MediaTypeImageIndex:
	default:
		return "", fmt.Errorf("unknown content type: %s", mediaType)
	}

	// an attestation is listed for the platform unknown/unknown, so it never matches one
	matcher := platforms.NewMatcher(platform)
	for _, m := range index.Manifests {
		if m.Platform != nil && matcher.Match(*m.Platform) {
			return m.Digest.String(), nil
		}
	}

	return "", fmt.Errorf("the index %s publishes no image for %s", digest, platforms.Format(platform))
}

// CompareDigest ...
func CompareDigest(imageName string, repoDigests []string) (bool, error) {
	digest, err := RegistryDigest(imageName)
	if err != nil {
		return false, err
	}

	return ContainsDigest(repoDigests, digest), nil
}

// TransformAuth from a base64 encoded json object to base64 encoded string
func TransformAuth(registryAuth string) string {
	// EncodeAuth writes the URL alphabet, which differs from the standard one as soon as the login
	// holds a "?" or a "~" at the wrong place: read with the standard one, such a login was sent whole
	// to the registry, and its update check signed in with nonsense
	b, err := base64.URLEncoding.DecodeString(registryAuth)
	if err != nil {
		b, _ = base64.StdEncoding.DecodeString(registryAuth)
	}
	credentials := &RegistryCredentials{}
	_ = json.Unmarshal(b, credentials)

	if credentials.Username != "" && credentials.Password != "" {
		ba := []byte(fmt.Sprintf("%s:%s", credentials.Username, credentials.Password))
		registryAuth = base64.StdEncoding.EncodeToString(ba)
	}

	return registryAuth
}

// GetDigest from registry using a HEAD request to prevent rate limiting
func GetDigest(url string, token string) (string, error) {
	if token == "" {
		return "", errors.New("could not fetch token")
	}

	req, _ := http.NewRequest(http.MethodHead, url, nil)
	addDefaultHeaders(&req.Header, token)

	res, err := httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		wwwAuthHeader := res.Header.Get("www-authenticate")
		if wwwAuthHeader == "" {
			wwwAuthHeader = "not present"
		}
		return "", &RegistryStatusError{Status: res.Status, Code: res.StatusCode, Auth: wwwAuthHeader}
	}
	return res.Header.Get(ContentDigestHeader), nil
}

func GetManifest(ctx context.Context, imageName string) (interface{}, string, error) {
	token, url, err := tokenAndURL(imageName)
	if err != nil {
		return nil, "", err
	}

	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req = req.WithContext(ctx)
	addDefaultHeaders(&req.Header, token)

	res, err := httpClient().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("registry responded to head request with %q", res.Status)
	}

	contentType := res.Header.Get("Content-Type")

	buf, err := ioutil.ReadAll(res.Body)
	if err != nil {
		return nil, "", err
	}

	var baseManifest manifest.Versioned
	if err := json.Unmarshal(buf, &baseManifest); err != nil {
		return nil, contentType, fmt.Errorf("not a manifest content: %w", err)
	}

	manifest, ok := map[string]interface{}{
		schema1.MediaTypeSignedManifest:    schema1.SignedManifest{},
		schema2.MediaTypeManifest:          schema2.Manifest{},
		manifestlist.MediaTypeManifestList: manifestlist.ManifestList{},
		v1.MediaTypeImageIndex:             manifestlist.ManifestList{},
	}[contentType]

	if !ok {
		return nil, contentType, fmt.Errorf("unknown content type: %s", contentType)
	}

	if err := json.Unmarshal(buf, &manifest); err != nil {
		return nil, "", err
	}

	return manifest, contentType, nil
}

func tokenAndURL(imageName string) (string, string, error) {
	opts, err := GetPullOptions(imageName)
	if err != nil {
		return "", "", err
	}

	return tokenAndURLWith(imageName, opts.RegistryAuth)
}

// tokenAndURL with the box's login for the image already read (EncodedAuth's form).
func tokenAndURLWith(imageName, auth string) (string, string, error) {
	registryAuth := TransformAuth(auth)
	challenge, err := GetChallenge(imageName)
	if err != nil {
		return "", "", err
	}

	token, err := GetToken(challenge, registryAuth, imageName)
	if err != nil {
		return "", "", err
	}

	url, err := BuildManifestURL(imageName)
	if err != nil {
		return "", "", err
	}

	return token, url, nil
}

// registryTimeout bounds one call to a registry, end to end.
//
// The transport's dial and TLS timeouts do not cover waiting for response headers, so
// without this a registry that completes the handshake and then goes quiet holds its
// goroutine for the life of the process. That used to be one request; the image check
// makes one such call per installed image, on goroutines nothing cancels.
const registryTimeout = 20 * time.Second

func httpClient() *http.Client {
	return &http.Client{Timeout: registryTimeout, Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		DisableKeepAlives:     true,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true}, // nolint:gosec
		TLSHandshakeTimeout:   10 * time.Second,
	}}
}

func addDefaultHeaders(header *http.Header, token string) {
	header.Add("Authorization", token)
	// header.Add("Accept", schema2.MediaTypeManifest)
	header.Add("Accept", manifestlist.MediaTypeManifestList)
	// header.Add("Accept", schema1.MediaTypeManifest)
	header.Add("Accept", v1.MediaTypeImageIndex)
}
