package snapshotjournal

import (
	"bytes"
	"io/fs"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	aggregatedDiscoveryAPIFile  = "aggregated-discovery-api.yaml"
	aggregatedDiscoveryAPIsFile = "aggregated-discovery-apis.yaml"
)

// Discovery overrides manifestclient's aggregated-discovery-api.yaml (/api)
// and/or aggregated-discovery-apis.yaml (/apis) in the scenario snapshot.
// When a field is empty, manifestclient falls back to the snapshot's own file
// or its embedded default.
type Discovery struct {
	// API overrides aggregated-discovery-api.yaml (/api, core v1 resources).
	API []byte
	// APIs overrides aggregated-discovery-apis.yaml (/apis, named API groups).
	APIs []byte
}

// MarshalAPIGroupDiscovery encodes one or more APIGroupDiscovery entries into
// an apidiscovery.k8s.io/v2 APIGroupDiscoveryList YAML document suitable for
// Discovery.API (core group "") or Discovery.APIs (named API groups).
func MarshalAPIGroupDiscovery(groups ...apidiscoveryv2.APIGroupDiscovery) ([]byte, error) {
	list := apidiscoveryv2.APIGroupDiscoveryList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: apidiscoveryv2.SchemeGroupVersion.String(),
			Kind:       "APIGroupDiscoveryList",
		},
		Items: groups,
	}
	return yaml.Marshal(list)
}

func withDiscovery(baseFS fs.FS, d Discovery) fs.FS {
	if len(d.API) == 0 && len(d.APIs) == 0 {
		return baseFS
	}
	overrides := make(map[string][]byte, 2)
	if len(d.API) > 0 {
		overrides[aggregatedDiscoveryAPIFile] = d.API
	}
	if len(d.APIs) > 0 {
		overrides[aggregatedDiscoveryAPIsFile] = d.APIs
	}
	return overlayFS{
		base:      baseFS,
		overrides: overrides,
	}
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
