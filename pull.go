// Part 2: beyond the tutorial. Pull real images from Docker Hub.
//
// An image is a list of layers. Each layer is a .tar.gz of files. Unpack them
// in order, one on top of the other, and you get the image's root folder.
// Every piece is named by the SHA-256 of its bytes (its "digest"), so we can
// check that what we downloaded is exactly what the registry promised.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Variables, not constants, so the tests can point them at a fake registry and a temp folder.
var (
	registryURL = "https://registry-1.docker.io"
	storeDir    = "/var/lib/mydocker"
)

var httpClient = &http.Client{Timeout: 10 * time.Minute}

// A manifest is either an index (one entry per CPU type) or an image manifest (config + layers).
type manifest struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	} `json:"manifests"`
	Config descriptor   `json:"config"`
	Layers []descriptor `json:"layers"`
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// imageConfig is the part of the image's config blob that "run" needs.
type imageConfig struct {
	Env        []string
	Cmd        []string
	WorkingDir string
}

type image struct {
	imageConfig
	Rootfs string
}

var acceptManifests = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

// parseRef turns "alpine" into ("library/alpine", "latest"), and "me/app:1.0" into ("me/app", "1.0").
func parseRef(ref string) (repo, tag string) {
	repo, tag = ref, "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	if !strings.Contains(repo, "/") {
		repo = "library/" + repo // official images live under "library"
	}
	return repo, tag
}

func imageDir(repo, tag string) string {
	return filepath.Join(storeDir, "images", repo, tag)
}

// pull downloads an image and unpacks it into storeDir/images/<repo>/<tag>/rootfs.
func pull(ref string) error {
	repo, tag := parseRef(ref)
	reg := &registry{repo: repo}
	fmt.Printf("pulling %s:%s\n", repo, tag)

	m, err := reg.manifest(tag, "")
	if err != nil {
		return err
	}
	if len(m.Manifests) > 0 { // an index: pick the entry for this machine
		digest := ""
		for _, entry := range m.Manifests {
			if entry.Platform.OS == "linux" && entry.Platform.Architecture == runtime.GOARCH {
				digest = entry.Digest
				break
			}
		}
		if digest == "" {
			return fmt.Errorf("%s:%s has no image for linux/%s", repo, tag, runtime.GOARCH)
		}
		fmt.Printf("  image for linux/%s: %s\n", runtime.GOARCH, short(digest))
		if m, err = reg.manifest(digest, digest); err != nil {
			return err
		}
	}

	configPath, err := reg.blob(m.Config.Digest)
	if err != nil {
		return err
	}
	var config struct {
		Config struct {
			Env        []string
			Entrypoint []string
			Cmd        []string
			WorkingDir string
		} `json:"config"`
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("image config: %w", err)
	}

	// Unpack into rootfs.new and swap it in at the end: a pull that fails or is
	// stopped half way never breaks the image that is already there.
	dir := imageDir(repo, tag)
	rootfs := filepath.Join(dir, "rootfs")
	fresh := rootfs + ".new"
	if err := os.RemoveAll(fresh); err != nil { // left over from a pull that was stopped
		return err
	}
	if err := os.MkdirAll(fresh, 0755); err != nil {
		return err
	}
	for _, layer := range m.Layers {
		if !strings.HasSuffix(layer.MediaType, "gzip") {
			return fmt.Errorf("layer %s: unsupported type %s", short(layer.Digest), layer.MediaType)
		}
		path, err := reg.blob(layer.Digest)
		if err != nil {
			return err
		}
		if err := extractLayer(fresh, path); err != nil {
			return fmt.Errorf("layer %s: %w", short(layer.Digest), err)
		}
	}
	if err := os.RemoveAll(rootfs); err != nil {
		return err
	}
	if err := os.Rename(fresh, rootfs); err != nil {
		return err
	}

	c := config.Config
	saved := imageConfig{Env: c.Env, Cmd: append(c.Entrypoint, c.Cmd...), WorkingDir: c.WorkingDir}
	if len(saved.Env) == 0 {
		saved.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}
	data, _ = json.MarshalIndent(saved, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0644); err != nil {
		return err
	}
	fmt.Printf("pulled %s:%s (%d layers), default command %v\n", repo, tag, len(m.Layers), saved.Cmd)
	return nil
}

// loadImage finds a pulled image for "run".
func loadImage(ref string) (image, error) {
	repo, tag := parseRef(ref)
	dir := imageDir(repo, tag)
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return image{}, fmt.Errorf("image %s:%s not found: run \"mydocker pull %s\" first", repo, tag, ref)
	}
	if err != nil {
		return image{}, err
	}
	img := image{Rootfs: filepath.Join(dir, "rootfs")}
	return img, json.Unmarshal(data, &img.imageConfig)
}

// images lists the pulled images.
func images() error {
	configs, err := filepath.Glob(filepath.Join(storeDir, "images", "*", "*", "*", "config.json"))
	if err != nil {
		return err
	}
	for _, c := range configs {
		rel, _ := filepath.Rel(filepath.Join(storeDir, "images"), filepath.Dir(c)) // library/alpine/latest
		repo, tag := filepath.Dir(rel), filepath.Base(rel)
		fmt.Printf("%s:%s\n", strings.TrimPrefix(repo, "library/"), tag)
	}
	return nil
}

// --- talking to the registry ---------------------------------------------------

type registry struct {
	repo  string
	token string
}

// get sends a GET. When the registry answers 401, it says where to get a token
// (WWW-Authenticate); we fetch an anonymous one and try again once.
func (r *registry) get(url string, accept []string) (*http.Response, error) {
	for try := 0; try < 2; try++ {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", strings.Join(accept, ", "))
		if r.token != "" {
			req.Header.Set("Authorization", "Bearer "+r.token)
		}
		resp, err := httpClient.Do(req) // blob downloads redirect to a CDN; Go drops our token there
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && r.token == "" {
			challenge := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			if r.token, err = fetchToken(challenge); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
			resp.Body.Close()
			return nil, fmt.Errorf("GET %s: %s %s", url, resp.Status, strings.TrimSpace(string(body)))
		}
		return resp, nil
	}
	return nil, fmt.Errorf("GET %s: still not allowed after getting a token", url)
}

// fetchToken reads a challenge like
//
//	Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/alpine:pull"
//
// and asks the realm for a token.
func fetchToken(challenge string) (string, error) {
	params := map[string]string{}
	// shortcut: split on commas; fine for registry challenges, whose values have no commas.
	for _, part := range strings.Split(strings.TrimPrefix(challenge, "Bearer "), ",") {
		if k, v, ok := strings.Cut(part, "="); ok {
			params[strings.TrimSpace(k)] = strings.Trim(v, `"`)
		}
	}
	if params["realm"] == "" {
		return "", fmt.Errorf("registry wants a login we do not understand: %q", challenge)
	}
	url := params["realm"] + "?service=" + params["service"] + "&scope=" + params["scope"]
	resp, err := httpClient.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token: %s", resp.Status)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	return body.Token, nil
}

// manifest fetches a manifest by tag or digest. When we ask by digest, we check the bytes match it.
func (r *registry) manifest(reference, wantDigest string) (manifest, error) {
	var m manifest
	resp, err := r.get(registryURL+"/v2/"+r.repo+"/manifests/"+reference, acceptManifests)
	if err != nil {
		return m, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return m, err
	}
	if wantDigest != "" {
		if got := "sha256:" + hexSHA256(data); got != wantDigest {
			return m, fmt.Errorf("manifest digest mismatch: want %s, got %s", wantDigest, got)
		}
	}
	return m, json.Unmarshal(data, &m)
}

// blob downloads one blob into storeDir/blobs/sha256/<hex> and returns its path.
// A blob that is already there (and still matches its digest) is not downloaded again.
func (r *registry) blob(digest string) (string, error) {
	hexDigest, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(hexDigest) != 64 {
		return "", fmt.Errorf("unsupported digest %q", digest)
	}
	path := filepath.Join(storeDir, "blobs", "sha256", hexDigest)
	if got, err := fileSHA256(path); err == nil && got == hexDigest {
		fmt.Printf("  %s: already here\n", short(digest))
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}

	resp, err := r.get(registryURL+"/v2/"+r.repo+"/blobs/"+digest, []string{"*/*"})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body) // hash while we write: one pass
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hexDigest {
		os.Remove(tmp)
		return "", fmt.Errorf("blob digest mismatch: want %s, got sha256:%s", digest, got)
	}
	if err := os.Rename(tmp, path); err != nil { // only a checked blob gets the real name
		return "", err
	}
	fmt.Printf("  %s: downloaded %.1f MB\n", short(digest), float64(n)/1e6)
	return path, nil
}

// --- unpacking layers ----------------------------------------------------------

// extractLayer unpacks one .tar.gz layer on top of rootfs.
// Files named ".wh.<name>" are whiteouts: they delete <name> from the layers below.
func extractLayer(rootfs, layerPath string) error {
	f, err := os.Open(layerPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safePath(rootfs, hdr.Name)
		if err != nil {
			return err
		}
		dir, base := filepath.Split(target)

		if base == ".wh..wh..opq" { // opaque whiteout: hide everything below in this folder
			// shortcut: also hides entries of this same layer listed before it; real layers put it first.
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
			continue
		}
		if name, ok := strings.CutPrefix(base, ".wh."); ok {
			os.RemoveAll(filepath.Join(dir, name))
			continue
		}

		// Replace what is there, unless both are folders. RemoveAll never follows a symlink.
		if fi, err := os.Lstat(target); err == nil && !(fi.IsDir() && hdr.Typeflag == tar.TypeDir) {
			if err := os.RemoveAll(target); err != nil {
				return err
			}
		}

		mode := hdr.FileInfo().Mode()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			// The link text is not checked: it is only followed later, inside the chroot.
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			source, err := safePath(rootfs, hdr.Linkname)
			if err != nil {
				return err
			}
			if err := os.Link(source, target); err != nil {
				return err
			}
			continue // a hard link shares the owner and mode of its source
		default:
			continue // shortcut: device files and FIFOs are skipped; "run" makes a small /dev itself
		}

		if os.Geteuid() == 0 { // only root may give files to other users
			if err := os.Lchown(target, hdr.Uid, hdr.Gid); err != nil {
				return err
			}
		}
		if hdr.Typeflag != tar.TypeSymlink { // chmod after chown: chown clears setuid bits
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		}
	}
}

// safePath joins a name from a layer onto rootfs. Layers come from the internet, so it
// refuses names that would land outside rootfs: absolute paths, "..", or a path through
// a symlink (a link may point anywhere, for example to /etc on the host).
func safePath(rootfs, name string) (string, error) {
	clean := filepath.Clean(name)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe path in layer: %q", name)
	}
	p := rootfs
	for _, part := range strings.Split(filepath.Dir(clean), "/") {
		if part == "." {
			continue
		}
		p = filepath.Join(p, part)
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("unsafe path in layer: %q goes through the symlink %q", name, part)
		}
	}
	return filepath.Join(rootfs, clean), nil
}

func hexSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fileSHA256 hashes a file without reading it all into memory (layers can be big).
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// short makes "sha256:4abcf2066143..." into "sha256:4abcf2066143" (12 hex digits, like docker).
func short(digest string) string {
	if len(digest) > 19 {
		return digest[:19]
	}
	return digest
}
