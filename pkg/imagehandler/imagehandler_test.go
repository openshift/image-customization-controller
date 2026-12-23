/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package imagehandler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/openshift/image-customization-controller/pkg/env"
)

const testImageContent = `aiosetnarsetin`

// requestTimeout bounds every HTTP request made by these tests, so a hung
// reader fails the test instead of blocking it.
const requestTimeout = 30 * time.Second

func TestImageHandler(t *testing.T) {
	req, err := http.NewRequest("GET", "/host-xyz-45-uuid", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	imageServer := testImageFileSystem(t)

	handler := http.FileServer(imageServer.FileSystem())
	handler.ServeHTTP(rr, req)

	// Check the status code is what we expect.
	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusOK)
	}

	// The served image is the base image with the ignition archive appended.
	if !strings.HasPrefix(rr.Body.String(), testImageContent) {
		t.Errorf("handler returned unexpected body: got %v want prefix %v",
			rr.Body.String(), testImageContent)
	}
	if rr.Body.Len() <= len(testImageContent) {
		t.Errorf("handler returned no ignition content: body length %d", rr.Body.Len())
	}
}

// testImageFileSystem returns an imageFileSystem backed by a real file on
// disk. A plain file is usable as an initramfs base image, since the reader
// just appends the ignition archive to whatever it contains.
func testImageFileSystem(t *testing.T) *imageFileSystem {
	t.Helper()

	baseFilename := filepath.Join(t.TempDir(), "ipa.initramfs")
	if err := os.WriteFile(baseFilename, []byte(testImageContent), 0600); err != nil {
		t.Fatal(err)
	}

	baseURL, _ := url.Parse("http://localhost:8080")
	return &imageFileSystem{
		log:      zap.New(zap.UseDevMode(true)),
		isoFiles: map[streamArchKey]*baseIso{},
		initramfsFiles: map[streamArchKey]*baseInitramfs{
			{arch: "host"}: newBaseInitramfs(baseFilename),
		},
		baseURL: baseURL,
		keys: map[string]string{
			"host-xyz-45-uuid": "host-xyz-45.initramfs",
		},
		images: map[string]*imageFile{
			"host-xyz-45.initramfs": {
				name:            "host-xyz-45-uuid",
				ignitionContent: []byte("asietonarst"),
				initramfs:       true,
			},
		},
		mu: &sync.Mutex{},
	}
}

// TestImageHandlerConcurrentRequests is a regression test: concurrent
// downloads of the same image used to share a single reader, which resulted in
// truncated and interleaved responses.
func TestImageHandlerConcurrentRequests(t *testing.T) {
	imageServer := testImageFileSystem(t)
	server := httptest.NewServer(http.FileServer(imageServer.FileSystem()))
	defer server.Close()

	client := server.Client()

	get := func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			server.URL+"/host-xyz-45-uuid", nil)
		if err != nil {
			return "", err
		}

		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("closing response body: %v", err)
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}

	// Fetch once on its own to get the expected content.
	expected, err := get()
	if err != nil {
		t.Fatal(err)
	}

	const concurrency = 20

	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			body, err := get()
			if err != nil {
				errs <- err
				return
			}
			switch {
			case len(body) != len(expected):
				errs <- fmt.Errorf("truncated download: got %d bytes, want %d",
					len(body), len(expected))
			case body != expected:
				// Same length, different bytes: readers interleaved.
				errs <- fmt.Errorf("corrupted download: %d bytes, but the content "+
					"differs from a download made on its own", len(body))
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}

// TestImageFileOpenIsIndependent checks that Open() never hands out the shared
// imageFile, so that two readers of the same image have no state in common.
func TestImageFileOpenIsIndependent(t *testing.T) {
	imageServer := testImageFileSystem(t)

	shared := imageServer.imageFileByName("host-xyz-45-uuid")
	if shared == nil {
		t.Fatal("test image not found")
	}

	first, err := imageServer.Open("/host-xyz-45-uuid")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer func() {
		if err := first.Close(); err != nil {
			t.Errorf("closing first reader: %v", err)
		}
	}()

	second, err := imageServer.Open("/host-xyz-45-uuid")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer func() {
		if err := second.Close(); err != nil {
			t.Errorf("closing second reader: %v", err)
		}
	}()

	if first == second {
		t.Fatal("Open returned the same file twice")
	}
	if shared.imageReader != nil {
		t.Error("Open initialized the shared imageFile")
	}

	// Drain the first reader; the second one must be unaffected.
	drained, err := io.ReadAll(first)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	body, err := io.ReadAll(second)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if len(body) == 0 || string(body) != string(drained) {
		t.Errorf("second reader returned %d bytes, want %d", len(body), len(drained))
	}
}

// TestImageFileInitRejectsReinitialization checks that Init() refuses to
// replace a reader that is already open, rather than leaking its descriptor.
func TestImageFileInitRejectsReinitialization(t *testing.T) {
	imageServer := testImageFileSystem(t)

	shared := imageServer.imageFileByName("host-xyz-45-uuid")
	if shared == nil {
		t.Fatal("test image not found")
	}
	base := imageServer.getBaseImage(shared.arch, shared.stream, shared.initramfs)
	if base == nil {
		t.Fatal("base image not found")
	}

	f := *shared
	if err := f.Init(base); err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("closing reader: %v", err)
		}
	}()

	opened := f.imageReader
	if err := f.Init(base); err == nil {
		t.Error("Init on an already initialized imageFile should fail")
	}
	if f.imageReader != opened {
		t.Error("a refused Init replaced the open reader")
	}
}

func TestImageHandlerRejectsDirectoryListing(t *testing.T) {
	imageServer := testImageFileSystem(t)
	handler := http.FileServer(imageServer.FileSystem())

	rr := httptest.NewRecorder()
	req, err := http.NewRequest("GET", "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Errorf("GET / returned status %v, want %v", rr.Code, http.StatusForbidden)
	}
	if strings.Contains(rr.Body.String(), "host-xyz-45-uuid") {
		t.Errorf("GET / leaked image name in body: %s", rr.Body.String())
	}

	rr = httptest.NewRecorder()
	req, err = http.NewRequest("GET", "/host-xyz-45-uuid", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("GET of known image returned status %v, want %v", rr.Code, http.StatusOK)
	}
}

func TestImageFileSystemOpenRootDenied(t *testing.T) {
	imageServer := testImageFileSystem(t)

	_, err := imageServer.Open("/")
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Open(/) error = %v, want %v", err, fs.ErrPermission)
	}

	_, err = imageServer.Readdir(-1)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Readdir error = %v, want %v", err, fs.ErrPermission)
	}
}

func TestNewImageHandler(t *testing.T) {
	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	ifs := imageFileSystem{
		baseURL:        baseUrl,
		keys:           map[string]string{},
		mu:             &sync.Mutex{},
		images:         map[string]*imageFile{},
		isoFiles:       map[streamArchKey]*baseIso{},
		initramfsFiles: map[streamArchKey]*baseInitramfs{},
	}

	iso := newBaseIso("dummyfile.iso")
	iso.size = 123456
	ifs.isoFiles[streamArchKey{arch: "host"}] = iso

	initramfs := newBaseInitramfs("dummyfile.initramfs")
	initramfs.size = 12345
	ifs.initramfsFiles[streamArchKey{arch: "host"}] = initramfs

	url1, err := ifs.ServeImage("test-key-1", "", "", []byte{}, false, false)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	url2, err := ifs.ServeImage("test-key-2", "", "", []byte{}, true, false)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	name2 := url2[22:]
	if ifs.imageFileByName(name2) == nil {
		t.Errorf("can't look up image file \"%s\"", name2)
	}

	url1again, err := ifs.ServeImage("test-key-1", "", "", []byte{}, false, false)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	if url1again != url1 {
		t.Errorf("inconsistent URLs for same key: %s %s", url1, url1again)
	}

	ifs.RemoveImage("test-key-1")
	url1yetagain, err := ifs.ServeImage("test-key-1", "", "", []byte{}, false, false)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if url1yetagain == url1 {
		t.Errorf("same URLs returned after removal: %s", url1yetagain)
	}
}

func TestNewImageHandlerStatic(t *testing.T) {
	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	ifs := imageFileSystem{
		baseURL:        baseUrl,
		keys:           map[string]string{},
		mu:             &sync.Mutex{},
		images:         map[string]*imageFile{},
		isoFiles:       map[streamArchKey]*baseIso{},
		initramfsFiles: map[streamArchKey]*baseInitramfs{},
	}

	iso := newBaseIso("dummyfile.iso")
	iso.size = 123456
	ifs.isoFiles[streamArchKey{arch: "host"}] = iso

	initramfs := newBaseInitramfs("dummyfile.initramfs")
	initramfs.size = 12345
	ifs.initramfsFiles[streamArchKey{arch: "host"}] = initramfs

	url1, err := ifs.ServeImage("test-name-1.iso", "", "", []byte{}, false, true)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	url2, err := ifs.ServeImage("test-name-2.initramfs", "", "", []byte{}, true, true)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	url1again, err := ifs.ServeImage("test-name-1.iso", "", "", []byte{}, false, true)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	url1Expected := "http://base.test:1234/test-name-1.iso"
	if url1 != url1Expected {
		t.Errorf("unexpected url %s (should be %s)", url1, url1Expected)
	}
	url2Expected := "http://base.test:1234/test-name-2.initramfs"
	if url2 != url2Expected {
		t.Errorf("unexpected url %s (should be %s)", url2, url2Expected)
	}
	if url1again != url1 {
		t.Errorf("inconsistent URLs for same key: %s %s", url1, url1again)
	}
}

func TestImagePattern(t *testing.T) {
	envInputs := &env.EnvInputs{
		DeployISO:    "/config/ipa.iso",
		DeployInitrd: "/config/ipa.initramfs",
	}

	tcs := []struct {
		name     string
		filename string
		arch     string
		kind     imageKind
		error    bool
	}{
		{
			name:     "host iso - exact path match",
			filename: "/config/ipa.iso",
			arch:     "host",
			kind:     imageKindISO,
		},
		{
			name:     "host initramfs - exact path match",
			filename: "/config/ipa.initramfs",
			arch:     "host",
			kind:     imageKindInitramfs,
		},
		{
			name:     "aarch64 iso - same directory as config",
			filename: "/config/ipa_aarch64.iso",
			arch:     "aarch64",
			kind:     imageKindISO,
		},
		{
			name:     "aarch64 initramfs - different directory from config",
			filename: "/images/ipa_aarch64.initramfs",
			arch:     "aarch64",
			kind:     imageKindInitramfs,
		},
		{
			name:     "x86_64 iso - different directory from config",
			filename: "/images/ipa_x86_64.iso",
			arch:     "x86_64",
			kind:     imageKindISO,
		},
		{
			name:     "x86_64 initramfs - relative path",
			filename: "ipa_x86_64.initramfs",
			arch:     "x86_64",
			kind:     imageKindInitramfs,
		},
		{
			name:     "aarch64 iso - period separator",
			filename: "ipa.aarch64.iso",
			arch:     "aarch64",
			kind:     imageKindISO,
		},
		{
			name:     "x86_64 initramfs - period separator",
			filename: "/images/ipa.x86_64.initramfs",
			arch:     "x86_64",
			kind:     imageKindInitramfs,
		},
		{
			name:     "invalid filename - different base name",
			filename: "/images/different-file_x86_64.iso",
			error:    true,
		},
		{
			name:     "invalid filename - different base name with arch pattern",
			filename: "different-file_aarch64.initramfs",
			error:    true,
		},
		{
			name:     "invalid filename - different base name with period separator",
			filename: "different-file.aarch64.initramfs",
			error:    true,
		},
		{
			name:     "invalid filename - no arch pattern",
			filename: "some-other-file.iso",
			error:    true,
		},
	}

	for _, tc := range tcs {
		t.Logf("testing %s", tc.name)
		ii, err := loadOSImage(envInputs, tc.filename)

		if err != nil && !tc.error {
			t.Errorf("got error: %v", err)
			return
		}

		if err == nil && tc.error {
			t.Errorf("expected error but got none")
			return
		}

		if tc.error {
			continue
		}

		if ii.arch != tc.arch {
			t.Errorf("arch: expected %s but got %s", tc.arch, ii.arch)
			return
		}

		if ii.kind != tc.kind {
			t.Errorf("kind: expected %d but got %d", tc.kind, ii.kind)
			return
		}
	}
}

func TestImagePatternWithStream(t *testing.T) {
	envInputs := &env.EnvInputs{
		DeployISO:    "/config/ipa.iso",
		DeployInitrd: "/config/ipa.initramfs",
	}

	tcs := []struct {
		name     string
		filename string
		arch     string
		stream   string
		kind     imageKind
		error    bool
	}{
		{
			name:     "stream iso - host arch",
			filename: "/config/ipa-rhel-9.iso",
			arch:     "host",
			stream:   "rhel-9",
			kind:     imageKindISO,
		},
		{
			name:     "stream iso with arch",
			filename: "/config/ipa-rhel-9_aarch64.iso",
			arch:     "aarch64",
			stream:   "rhel-9",
			kind:     imageKindISO,
		},
		{
			name:     "stream initramfs - host arch",
			filename: "/config/ipa-rhel-10.initramfs",
			arch:     "host",
			stream:   "rhel-10",
			kind:     imageKindInitramfs,
		},
		{
			name:     "stream initramfs with arch (period separator)",
			filename: "/config/ipa-rhel-10.x86_64.initramfs",
			arch:     "x86_64",
			stream:   "rhel-10",
			kind:     imageKindInitramfs,
		},
		{
			name:     "stream iso with arch (underscore separator)",
			filename: "/images/ipa-rhel-10_aarch64.iso",
			arch:     "aarch64",
			stream:   "rhel-10",
			kind:     imageKindISO,
		},
		{
			name:     "non-stream file still matches as arch-only",
			filename: "/config/ipa_aarch64.iso",
			arch:     "aarch64",
			kind:     imageKindISO,
		},
		{
			name:     "exact match still works",
			filename: "/config/ipa.iso",
			arch:     "host",
			kind:     imageKindISO,
		},
		{
			name:     "invalid filename - different base name with stream",
			filename: "/images/different-rhel-9_x86_64.iso",
			error:    true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			ii, err := loadOSImage(envInputs, tc.filename)

			if err != nil && !tc.error {
				t.Errorf("got error: %v", err)
				return
			}

			if err == nil && tc.error {
				t.Errorf("expected error but got none")
				return
			}

			if tc.error {
				return
			}

			if ii.arch != tc.arch {
				t.Errorf("arch: expected %s but got %s", tc.arch, ii.arch)
			}

			if ii.stream != tc.stream {
				t.Errorf("stream: expected %s but got %s", tc.stream, ii.stream)
			}

			if ii.kind != tc.kind {
				t.Errorf("kind: expected %d but got %d", tc.kind, ii.kind)
			}
		})
	}
}

func TestImagePatternWithKernel(t *testing.T) {
	envInputs := &env.EnvInputs{
		DeployISO:    "/config/ipa.iso",
		DeployInitrd: "/config/ipa.initramfs",
		DeployKernel: "/config/ipa.kernel",
	}

	tcs := []struct {
		name     string
		filename string
		arch     string
		kind     imageKind
		error    bool
	}{
		{
			name:     "host kernel - exact path match",
			filename: "/config/ipa.kernel",
			arch:     "host",
			kind:     imageKindKernel,
		},
		{
			name:     "aarch64 kernel - underscore separator",
			filename: "/config/ipa_aarch64.kernel",
			arch:     "aarch64",
			kind:     imageKindKernel,
		},
		{
			name:     "x86_64 kernel - period separator",
			filename: "/images/ipa.x86_64.kernel",
			arch:     "x86_64",
			kind:     imageKindKernel,
		},
		{
			name:     "host iso still works",
			filename: "/config/ipa.iso",
			arch:     "host",
			kind:     imageKindISO,
		},
		{
			name:     "host initramfs still works",
			filename: "/config/ipa.initramfs",
			arch:     "host",
			kind:     imageKindInitramfs,
		},
		{
			name:     "invalid kernel - different base name",
			filename: "/images/different-file_x86_64.kernel",
			error:    true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			ii, err := loadOSImage(envInputs, tc.filename)

			if err != nil && !tc.error {
				t.Errorf("got error: %v", err)
				return
			}

			if err == nil && tc.error {
				t.Errorf("expected error but got none")
				return
			}

			if tc.error {
				return
			}

			if ii.arch != tc.arch {
				t.Errorf("arch: expected %s but got %s", tc.arch, ii.arch)
			}

			if ii.kind != tc.kind {
				t.Errorf("kind: expected %d but got %d", tc.kind, ii.kind)
			}
		})
	}
}

func TestImagePatternBaseImagesOutsideSharedDir(t *testing.T) {
	// Test that base deploy images can be located anywhere, not just in ImageSharedDir
	envInputs := &env.EnvInputs{
		DeployISO:      "/config/base/ipa.iso",       // Outside shared dir
		DeployInitrd:   "/config/base/ipa.initramfs", // Outside shared dir
		ImageSharedDir: "/shared/images",             // Different directory
	}

	tcs := []struct {
		name     string
		filename string
		arch     string
		kind     imageKind
		error    bool
	}{
		{
			name:     "base iso outside shared dir",
			filename: "/config/base/ipa.iso",
			arch:     "host",
			kind:     imageKindISO,
		},
		{
			name:     "base initramfs outside shared dir",
			filename: "/config/base/ipa.initramfs",
			arch:     "host",
			kind:     imageKindInitramfs,
		},
		{
			name:     "arch-specific iso in shared dir",
			filename: "/shared/images/ipa_aarch64.iso",
			arch:     "aarch64",
			kind:     imageKindISO,
		},
		{
			name:     "arch-specific initramfs in shared dir",
			filename: "/shared/images/ipa.x86_64.initramfs",
			arch:     "x86_64",
			kind:     imageKindInitramfs,
		},
	}

	for _, tc := range tcs {
		t.Logf("testing %s", tc.name)
		ii, err := loadOSImage(envInputs, tc.filename)

		if err != nil && !tc.error {
			t.Errorf("got error: %v", err)
			return
		}

		if err == nil && tc.error {
			t.Errorf("expected error but got none")
			return
		}

		if tc.error {
			continue
		}

		if ii.arch != tc.arch {
			t.Errorf("arch: expected %s but got %s", tc.arch, ii.arch)
			return
		}

		if ii.kind != tc.kind {
			t.Errorf("kind: expected %d but got %d", tc.kind, ii.kind)
			return
		}
	}
}

func TestImagePatternAutoDiscovery(t *testing.T) {
	envInputs := &env.EnvInputs{
		DeployISO:    "/config/base/ipa.iso",
		DeployInitrd: "/opt/images/ipa.initramfs",
	}

	tcs := []struct {
		name     string
		filename string
		arch     string
		kind     imageKind
		error    bool
	}{
		{
			name:     "base iso auto-discovery",
			filename: "/config/base/ipa.iso",
			arch:     "host",
			kind:     imageKindISO,
		},
		{
			name:     "base initramfs auto-discovery",
			filename: "/opt/images/ipa.initramfs",
			arch:     "host",
			kind:     imageKindInitramfs,
		},
		{
			name:     "arch-specific iso in base iso directory",
			filename: "/config/base/ipa_aarch64.iso",
			arch:     "aarch64",
			kind:     imageKindISO,
		},
		{
			name:     "arch-specific initramfs in base initramfs directory",
			filename: "/opt/images/ipa.x86_64.initramfs",
			arch:     "x86_64",
			kind:     imageKindInitramfs,
		},
		{
			name:     "invalid filename in auto-discovered directory",
			filename: "/config/base/different-file_x86_64.iso",
			error:    true,
		},
	}

	for _, tc := range tcs {
		t.Logf("testing %s", tc.name)
		ii, err := loadOSImage(envInputs, tc.filename)

		if err != nil && !tc.error {
			t.Errorf("got error: %v", err)
			return
		}

		if err == nil && tc.error {
			t.Errorf("expected error but got none")
			return
		}

		if tc.error {
			continue
		}

		if ii.arch != tc.arch {
			t.Errorf("arch: expected %s but got %s", tc.arch, ii.arch)
			return
		}

		if ii.kind != tc.kind {
			t.Errorf("kind: expected %d but got %d", tc.kind, ii.kind)
			return
		}
	}
}

func TestArchitectureFallback(t *testing.T) {
	tempDir := t.TempDir()

	envInputs := &env.EnvInputs{
		DeployISO:      filepath.Join(tempDir, "ipa.iso"),
		DeployInitrd:   filepath.Join(tempDir, "ipa.initramfs"),
		ImageSharedDir: tempDir,
	}

	// Create host images only (no architecture-specific images)
	err := os.WriteFile(envInputs.DeployISO, []byte("test iso"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(envInputs.DeployInitrd, []byte("test initramfs"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))
	handler, err := NewImageHandler(logger, baseUrl, envInputs)
	if err != nil {
		t.Fatal(err)
	}

	// Get the host architecture that should trigger fallback
	hostArch := env.HostArchitecture()

	// Test that host architecture is supported
	if !handler.HasImagesForArchitecture(hostArch) {
		t.Errorf("Expected HasImagesForArchitecture to return true for host architecture %s, but got false", hostArch)
	}

	// Test ISO fallback - should succeed because it falls back to host image
	isoURL, err := handler.ServeImage("test-key", hostArch, "", []byte{}, false, false)
	if err != nil {
		t.Errorf("Expected ISO fallback to succeed for arch %s, got error: %v", hostArch, err)
	}
	if isoURL == "" {
		t.Errorf("Expected ISO URL for arch %s, got empty string", hostArch)
	}

	// Test initramfs fallback - should succeed because it falls back to host image
	initramfsURL, err := handler.ServeImage("test-key-initramfs", hostArch, "", []byte{}, true, false)
	if err != nil {
		t.Errorf("Expected initramfs fallback to succeed for arch %s, got error: %v", hostArch, err)
	}
	if initramfsURL == "" {
		t.Errorf("Expected initramfs URL for arch %s, got empty string", hostArch)
	}

	// Test that non-host architecture is not supported
	nonHostArch := "some_other_arch"
	if nonHostArch == hostArch {
		nonHostArch = "definitely_not_host_arch"
	}

	if handler.HasImagesForArchitecture(nonHostArch) {
		t.Errorf("Expected HasImagesForArchitecture to return false for non-host architecture %s, but got true", nonHostArch)
	}
}

func TestHasImagesForArchitecture(t *testing.T) {
	tempDir := t.TempDir()

	envInputs := &env.EnvInputs{
		DeployISO:      filepath.Join(tempDir, "ipa.iso"),
		DeployInitrd:   filepath.Join(tempDir, "ipa.initramfs"),
		ImageSharedDir: tempDir,
	}

	// Create host images only (no architecture-specific images)
	err := os.WriteFile(envInputs.DeployISO, []byte("test iso"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(envInputs.DeployInitrd, []byte("test initramfs"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	// Create architecture-specific images for aarch64
	err = os.WriteFile(filepath.Join(tempDir, "ipa_aarch64.iso"), []byte("aarch64 iso"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(tempDir, "ipa_aarch64.initramfs"), []byte("aarch64 initramfs"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))
	handler, err := NewImageHandler(logger, baseUrl, envInputs)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		arch      string
		supported bool
		desc      string
	}{
		{"aarch64", true, "aarch64 with both ISO and initramfs files"},
		{"ppc64le", false, "ppc64le with no files available"},
		{env.HostArchitecture(), true, "host architecture with fallback to host files"},
		{"unsupported_arch", false, "unsupported architecture"},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			supported := handler.HasImagesForArchitecture(tc.arch)
			if supported != tc.supported {
				t.Errorf("HasImagesForArchitecture(%s): expected %t, got %t", tc.arch, tc.supported, supported)
			}
		})
	}
}

func TestHasImagesForArchitectureWithKernel(t *testing.T) {
	// Verify that having a kernel file does NOT affect HasImagesForArchitecture
	tempDir := t.TempDir()

	// Pick an architecture different from the host for the kernel-only test
	// to avoid fallback logic matching host images
	kernelOnlyArch := "x86_64"
	if env.HostArchitecture() == "x86_64" {
		kernelOnlyArch = "aarch64"
	}

	envInputs := &env.EnvInputs{
		DeployISO:      filepath.Join(tempDir, "ipa.iso"),
		DeployInitrd:   filepath.Join(tempDir, "ipa.initramfs"),
		DeployKernel:   filepath.Join(tempDir, "ipa.kernel"),
		ImageSharedDir: tempDir,
	}

	// Create host images
	err := os.WriteFile(envInputs.DeployISO, []byte("test iso"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(envInputs.DeployInitrd, []byte("test initramfs"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(envInputs.DeployKernel, []byte("test kernel"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	// Create kernel-only file for non-host architecture (no ISO/initramfs)
	kernelOnlyFile := filepath.Join(tempDir, fmt.Sprintf("ipa_%s.kernel", kernelOnlyArch))
	err = os.WriteFile(kernelOnlyFile, []byte("kernel only"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))
	handler, err := NewImageHandler(logger, baseUrl, envInputs)
	if err != nil {
		t.Fatal(err)
	}

	// kernelOnlyArch has only kernel, not ISO+initramfs, so should NOT be supported
	if handler.HasImagesForArchitecture(kernelOnlyArch) {
		t.Errorf("HasImagesForArchitecture should return false for %s with only kernel file", kernelOnlyArch)
	}

	// host arch should still be supported (has ISO + initramfs)
	if !handler.HasImagesForArchitecture(env.HostArchitecture()) {
		t.Error("HasImagesForArchitecture should return true for host architecture")
	}
}

func TestHasImagesForArchitectureWithStreams(t *testing.T) {
	tempDir := t.TempDir()

	envInputs := &env.EnvInputs{
		DeployISO:      filepath.Join(tempDir, "ipa.iso"),
		DeployInitrd:   filepath.Join(tempDir, "ipa.initramfs"),
		ImageSharedDir: tempDir,
	}

	// Create stream-qualified images only (no default-stream images)
	err := os.WriteFile(filepath.Join(tempDir, "ipa-rhel-9_aarch64.iso"), []byte("rhel9 aarch64 iso"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(tempDir, "ipa-rhel-9_aarch64.initramfs"), []byte("rhel9 aarch64 initramfs"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))
	handler, err := NewImageHandler(logger, baseUrl, envInputs)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		arch      string
		supported bool
		desc      string
	}{
		{"aarch64", true, "aarch64 with stream-qualified ISO and initramfs"},
		{"x86_64", false, "x86_64 with no files in any stream"},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			supported := handler.HasImagesForArchitecture(tc.arch)
			if supported != tc.supported {
				t.Errorf("HasImagesForArchitecture(%s): expected %t, got %t", tc.arch, tc.supported, supported)
			}
		})
	}
}

func TestServeKernel(t *testing.T) {
	tempDir := t.TempDir()

	// Create kernel files
	kernelPath := filepath.Join(tempDir, "ipa.kernel")
	err := os.WriteFile(kernelPath, []byte("test kernel content"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	aarch64KernelPath := filepath.Join(tempDir, "ipa_aarch64.kernel")
	err = os.WriteFile(aarch64KernelPath, []byte("aarch64 kernel content"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))

	ifs := &imageFileSystem{
		log:            logger,
		isoFiles:       map[streamArchKey]*baseIso{},
		initramfsFiles: map[streamArchKey]*baseInitramfs{},
		kernelFiles: map[streamArchKey]*baseKernel{
			{arch: "host"}:    newBaseKernel(kernelPath),
			{arch: "aarch64"}: newBaseKernel(aarch64KernelPath),
		},
		baseURL: baseUrl,
		keys:    map[string]string{},
		images:  map[string]*imageFile{},
		mu:      &sync.Mutex{},
	}

	// Test serving kernel for aarch64
	kernelURL, err := ifs.ServeKernel("aarch64", "")
	if err != nil {
		t.Fatalf("unexpected error serving aarch64 kernel: %v", err)
	}
	expected := "http://base.test:1234/kernel-aarch64"
	if kernelURL != expected {
		t.Errorf("unexpected kernel URL: got %s, want %s", kernelURL, expected)
	}

	// Test serving kernel for host architecture (falls back to "host" key)
	hostKernelURL, err := ifs.ServeKernel(env.HostArchitecture(), "")
	if err != nil {
		t.Fatalf("unexpected error serving host kernel: %v", err)
	}
	if hostKernelURL == "" {
		t.Error("expected non-empty kernel URL for host architecture")
	}

	// Test serving kernel for unsupported architecture returns empty string
	noKernelURL, err := ifs.ServeKernel("ppc64le", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if noKernelURL != "" {
		t.Errorf("expected empty kernel URL for unsupported arch, got %s", noKernelURL)
	}

	// Test idempotency - serving same arch again returns same URL
	kernelURLAgain, err := ifs.ServeKernel("aarch64", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if kernelURLAgain != kernelURL {
		t.Errorf("inconsistent kernel URLs: %s vs %s", kernelURL, kernelURLAgain)
	}
}

func TestServeKernelNoKernelConfigured(t *testing.T) {
	baseUrl, err := url.Parse("http://base.test:1234")
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	logger := zap.New(zap.UseDevMode(true))

	ifs := &imageFileSystem{
		log:            logger,
		isoFiles:       map[streamArchKey]*baseIso{},
		initramfsFiles: map[streamArchKey]*baseInitramfs{},
		kernelFiles:    map[streamArchKey]*baseKernel{},
		baseURL:        baseUrl,
		keys:           map[string]string{},
		images:         map[string]*imageFile{},
		mu:             &sync.Mutex{},
	}

	// With no kernel files, ServeKernel should return empty string
	kernelURL, err := ifs.ServeKernel("x86_64", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if kernelURL != "" {
		t.Errorf("expected empty kernel URL when no kernels configured, got %s", kernelURL)
	}
}
