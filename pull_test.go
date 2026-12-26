package main

// Tests for "pull". They use a fake registry (net/http/httptest), so no network
// is needed, and a temp folder instead of /var/lib/mydocker.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type entry struct {
	name, body, link string
	kind             byte
}

// makeLayer builds a .tar.gz layer from entries.
func makeLayer(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		kind := e.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: kind, Mode: 0644, Size: int64(len(e.body)), Linkname: e.link}
		if kind == tar.TypeDir {
			hdr.Mode = 0755
		}
		if kind != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func digestOf(data []byte) string { return "sha256:" + hexSHA256(data) }

// fakeRegistry serves one image "library/demo:latest" the way Docker Hub does:
// 401 + token first, then an index with two platforms, then the manifest and blobs.
type fakeRegistry struct {
	*httptest.Server
	blobs     map[string][]byte
	blobGets  int
	tamper    bool // serve wrong bytes for layers
	tokenUsed bool
}

func newFakeRegistry(t *testing.T, layers ...[]byte) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{blobs: map[string][]byte{}}
	config, _ := json.Marshal(map[string]any{"config": map[string]any{
		"Env": []string{"PATH=/bin"}, "Cmd": []string{"/bin/echo", "hi"}, "WorkingDir": "/work",
	}})
	f.blobs[digestOf(config)] = config
	var layerDescs []descriptor
	for _, l := range layers {
		f.blobs[digestOf(l)] = l
		layerDescs = append(layerDescs, descriptor{MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", Digest: digestOf(l)})
	}
	imageManifest, _ := json.Marshal(map[string]any{
		"config": descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: digestOf(config)},
		"layers": layerDescs,
	})
	index, _ := json.Marshal(map[string]any{"manifests": []map[string]any{
		{"digest": "sha256:" + strings.Repeat("0", 64), "platform": map[string]string{"os": "linux", "architecture": "s390x"}},
		{"digest": digestOf(imageManifest), "platform": map[string]string{"os": "linux", "architecture": runtime.GOARCH}},
	}})

	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"token":"t123"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer t123" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test",scope="repository:library/demo:pull"`, f.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.tokenUsed = true
		switch {
		case r.URL.Path == "/v2/library/demo/manifests/latest":
			w.Write(index)
		case r.URL.Path == "/v2/library/demo/manifests/"+digestOf(imageManifest):
			w.Write(imageManifest)
		case strings.HasPrefix(r.URL.Path, "/v2/library/demo/blobs/"):
			data, ok := f.blobs[strings.TrimPrefix(r.URL.Path, "/v2/library/demo/blobs/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			f.blobGets++
			if f.tamper && !bytes.Equal(data, config) {
				data = append([]byte("evil"), data...)
			}
			w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	registryURL = f.URL
	storeDir = t.TempDir()
	return f
}

func rootfs() string { return filepath.Join(imageDir("library/demo", "latest"), "rootfs") }

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParseRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"alpine":           {"library/alpine", "latest"},
		"alpine:3.20":      {"library/alpine", "3.20"},
		"me/app:1.0":       {"me/app", "1.0"},
		"localhost:5000/x": {"localhost:5000/x", "latest"},
	} {
		repo, tag := parseRef(ref)
		if repo != want[0] || tag != want[1] {
			t.Errorf("parseRef(%q) = %q, %q; want %q, %q", ref, repo, tag, want[0], want[1])
		}
	}
}

func TestPullFromFakeRegistry(t *testing.T) {
	base := makeLayer(t,
		entry{name: "etc/", kind: tar.TypeDir},
		entry{name: "etc/hello", body: "hi\n"},
		entry{name: "gone.txt", body: "old\n"},
		entry{name: "bin/", kind: tar.TypeDir},
		entry{name: "bin/sh-link", kind: tar.TypeSymlink, link: "/bin/busybox"},
	)
	top := makeLayer(t,
		entry{name: ".wh.gone.txt"},               // whiteout: delete gone.txt from the layer below
		entry{name: "etc/hello", body: "hello\n"}, // a newer layer replaces a file
	)
	reg := newFakeRegistry(t, base, top)

	if err := pull("demo"); err != nil {
		t.Fatal(err)
	}
	if !reg.tokenUsed {
		t.Error("token was not used")
	}
	if got := readFile(t, filepath.Join(rootfs(), "etc/hello")); got != "hello\n" {
		t.Errorf("etc/hello = %q, want the top layer's version", got)
	}
	if _, err := os.Stat(filepath.Join(rootfs(), "gone.txt")); !os.IsNotExist(err) {
		t.Error("whiteout did not delete gone.txt")
	}
	if link, _ := os.Readlink(filepath.Join(rootfs(), "bin/sh-link")); link != "/bin/busybox" {
		t.Errorf("symlink = %q", link)
	}
	img, err := loadImage("demo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(img.Cmd, " ") != "/bin/echo hi" || img.WorkingDir != "/work" || img.Env[0] != "PATH=/bin" {
		t.Errorf("config = %+v", img.imageConfig)
	}
}

func TestPullSkipsLayersAlreadyHere(t *testing.T) {
	reg := newFakeRegistry(t, makeLayer(t, entry{name: "a.txt", body: "a\n"}))
	if err := pull("demo"); err != nil {
		t.Fatal(err)
	}
	first := reg.blobGets // config + 1 layer
	if err := pull("demo"); err != nil {
		t.Fatal(err)
	}
	if reg.blobGets != first {
		t.Errorf("second pull downloaded %d blobs again", reg.blobGets-first)
	}
	if readFile(t, filepath.Join(rootfs(), "a.txt")) != "a\n" {
		t.Error("rootfs not rebuilt from the cached layer")
	}
}

func TestDigestMismatchIsRejected(t *testing.T) {
	reg := newFakeRegistry(t, makeLayer(t, entry{name: "a.txt", body: "a\n"}))
	reg.tamper = true
	err := pull("demo")
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("err = %v, want a digest mismatch", err)
	}
	parts, _ := filepath.Glob(filepath.Join(storeDir, "blobs", "sha256", "*"))
	for _, p := range parts {
		if data, _ := os.ReadFile(p); bytes.HasPrefix(data, []byte("evil")) {
			t.Error("a bad blob was kept:", p)
		}
	}
}

func TestFailedPullKeepsOldImage(t *testing.T) {
	layer := makeLayer(t, entry{name: "a.txt", body: "a\n"})
	reg := newFakeRegistry(t, layer)
	if err := pull("demo"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(storeDir, "blobs", "sha256", hexSHA256(layer))) // force a new download
	reg.tamper = true
	if err := pull("demo"); err == nil {
		t.Fatal("tampered pull did not fail")
	}
	if readFile(t, filepath.Join(rootfs(), "a.txt")) != "a\n" {
		t.Error("the old image was broken by a failed pull")
	}
}

func TestLayerCannotEscapeRootfs(t *testing.T) {
	// Each layer tries to write evil.txt into "outside", the folder that holds rootfs.
	for name, layer := range map[string]func(outside string) []byte{
		"dot-dot": func(string) []byte { return makeLayer(t, entry{name: "../evil.txt", body: "x"}) },
		"absolute": func(outside string) []byte {
			return makeLayer(t, entry{name: filepath.Join(outside, "evil.txt"), body: "x"})
		},
		"via symlink": func(outside string) []byte {
			return makeLayer(t,
				entry{name: "link", kind: tar.TypeSymlink, link: outside},
				entry{name: "link/evil.txt", body: "x"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "rootfs")
			os.Mkdir(root, 0755)
			path := filepath.Join(dir, "layer.tar.gz")
			os.WriteFile(path, layer(dir), 0644)
			err := extractLayer(root, path)
			if err == nil || !strings.Contains(err.Error(), "unsafe path") {
				t.Fatalf("err = %v, want unsafe path", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "evil.txt")); err == nil {
				t.Error("file was written outside rootfs")
			}
		})
	}
}
