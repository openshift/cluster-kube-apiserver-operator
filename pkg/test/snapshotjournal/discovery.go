package snapshotjournal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sync"
	"testing/fstest"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	"sigs.k8s.io/yaml"

	"github.com/openshift/library-go/pkg/manifestclient"
)

const aggregatedDiscoveryAPIsFile = "aggregated-discovery-apis.yaml"

var (
	defaultAPIsDiscoveryOnce  sync.Once
	defaultAPIsDiscoveryBytes []byte
	defaultAPIsDiscoveryErr   error
)

// withExtraAPIGroups returns an fs.FS that overlays aggregated-discovery-apis.yaml
// with extra APIGroupDiscovery entries merged into either the fixture's own
// aggregated-discovery-apis.yaml (if present) or manifestclient's embedded
// default /apis discovery document.
//
// This allows tests exercising brand-new or prototype CRDs (not yet present in
// library-go's embedded discovery) to run without checking in a full copy of
// aggregated-discovery-apis.yaml per scenario.
func withExtraAPIGroups(baseFS fs.FS, extra []apidiscoveryv2.APIGroupDiscovery) (fs.FS, error) {
	if len(extra) == 0 {
		return baseFS, nil
	}

	var baseDiscovery apidiscoveryv2.APIGroupDiscoveryList
	fixtureBytes, err := fs.ReadFile(baseFS, aggregatedDiscoveryAPIsFile)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(fixtureBytes, &baseDiscovery); err != nil {
			return nil, fmt.Errorf("failed to parse fixture %s: %w", aggregatedDiscoveryAPIsFile, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		defaultBytes, err := loadDefaultAPIsDiscovery()
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(defaultBytes, &baseDiscovery); err != nil {
			return nil, fmt.Errorf("failed to parse default /apis discovery: %w", err)
		}
	default:
		return nil, fmt.Errorf("failed to read fixture %s: %w", aggregatedDiscoveryAPIsFile, err)
	}

	merged := mergeAPIGroupDiscovery(&baseDiscovery, extra)
	mergedYAML, err := yaml.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal merged %s: %w", aggregatedDiscoveryAPIsFile, err)
	}

	return overlayFS{
		base: baseFS,
		overrides: map[string][]byte{
			aggregatedDiscoveryAPIsFile: mergedYAML,
		},
	}, nil
}

func loadDefaultAPIsDiscovery() ([]byte, error) {
	defaultAPIsDiscoveryOnce.Do(func() {
		client := manifestclient.NewTestingHTTPClient(fstest.MapFS{}).GetHTTPClient()
		resp, err := client.Get("https://localhost/apis")
		if err != nil {
			defaultAPIsDiscoveryErr = fmt.Errorf("failed to query default /apis discovery from manifestclient: %w", err)
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			defaultAPIsDiscoveryErr = fmt.Errorf("failed to read default /apis discovery response: %w", err)
			return
		}
		if resp.StatusCode != http.StatusOK {
			defaultAPIsDiscoveryErr = fmt.Errorf("unexpected status %d reading default /apis discovery: %s", resp.StatusCode, string(body))
			return
		}
		defaultAPIsDiscoveryBytes = body
	})
	return defaultAPIsDiscoveryBytes, defaultAPIsDiscoveryErr
}

func mergeAPIGroupDiscovery(base *apidiscoveryv2.APIGroupDiscoveryList, extra []apidiscoveryv2.APIGroupDiscovery) *apidiscoveryv2.APIGroupDiscoveryList {
	out := base.DeepCopy()
	indexByName := make(map[string]int, len(out.Items))
	for i, item := range out.Items {
		indexByName[item.Name] = i
	}
	for _, group := range extra {
		groupCopy := *group.DeepCopy()
		if idx, exists := indexByName[groupCopy.Name]; exists {
			out.Items[idx] = groupCopy
		} else {
			indexByName[groupCopy.Name] = len(out.Items)
			out.Items = append(out.Items, groupCopy)
		}
	}
	return out
}

type overlayFS struct {
	base      fs.FS
	overrides map[string][]byte
}

func (o overlayFS) Open(name string) (fs.File, error) {
	if data, ok := o.overrides[name]; ok {
		return &memFile{name: name, data: data, reader: bytes.NewReader(data)}, nil
	}
	return o.base.Open(name)
}

func (o overlayFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(o.base, name)
}

type memFile struct {
	name   string
	data   []byte
	reader *bytes.Reader
}

func (f *memFile) Stat() (fs.FileInfo, error) {
	return memFileInfo{name: f.name, size: int64(len(f.data))}, nil
}
func (f *memFile) Read(p []byte) (int, error) { return f.reader.Read(p) }
func (f *memFile) Close() error               { return nil }

type memFileInfo struct {
	name string
	size int64
}

func (i memFileInfo) Name() string       { return i.name }
func (i memFileInfo) Size() int64        { return i.size }
func (i memFileInfo) Mode() fs.FileMode  { return 0444 }
func (i memFileInfo) ModTime() time.Time { return time.Time{} }
func (i memFileInfo) IsDir() bool        { return false }
func (i memFileInfo) Sys() any           { return nil }
