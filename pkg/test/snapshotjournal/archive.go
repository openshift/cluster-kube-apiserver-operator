package snapshotjournal

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/server"
	"sigs.k8s.io/yaml"

	"github.com/openshift/library-go/pkg/manifestclient"
)

const (
	// ScenarioFileExtension is the file extension discovered by RunDir.
	ScenarioFileExtension = ".mime"

	scenarioMetadataFilename = "scenario.yaml"

	defaultBoundary = "-------------------------------------"
)

var archiveRequestInfoResolver = server.NewRequestInfoResolver(&server.Config{
	LegacyAPIGroupPrefixes: sets.NewString(server.DefaultLegacyAPIPrefix),
})

type scenarioSpec struct {
	Name            string     `json:"name,omitempty"`
	Description     string     `json:"description,omitempty"`
	Now             *time.Time `json:"now,omitempty"`
	Controllers     []string   `json:"controllers,omitempty"`
	ExpectSyncError string     `json:"expectSyncError,omitempty"`
}

// ReadScenario loads a single-file multipart/mixed scenario (.mime) from disk.
func ReadScenario(filePath string) (Scenario, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return Scenario{}, fmt.Errorf("failed to read scenario %q: %w", filePath, err)
	}
	sc, err := DecodeScenario(bytes.NewReader(raw))
	if err != nil {
		return Scenario{}, fmt.Errorf("failed to parse scenario %q: %w", filePath, err)
	}
	if sc.Name == "" {
		sc.Name = strings.TrimSuffix(filepath.Base(filePath), ScenarioFileExtension)
	}
	return sc, nil
}

// RunFile loads a .mime scenario from filePath, lets configure attach Go-level
// wiring (Assemble, Discovery, Normalizers, etc.), and executes it.
// When -update is set, RunFile rewrites filePath with the recorded normalized
// mutations and verifies the write/read round trip.
func RunFile(t *testing.T, filePath string, configure func(t *testing.T, sc *Scenario)) *RunResult {
	t.Helper()

	sc, err := ReadScenario(filePath)
	if err != nil {
		t.Fatalf("snapshotjournal: %v", err)
	}
	return runLoadedFile(t, filePath, sc, configure)
}

// RunDir discovers all immediate *.mime scenario files under dir, sorts them by
// scenario Name, and runs each in its own subtest.
func RunDir(t *testing.T, dir string, configure func(t *testing.T, sc *Scenario)) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to read testdata directory %q: %v", dir, err)
	}

	type discovered struct {
		filePath string
		sc       Scenario
	}
	var scenarios []discovered
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ScenarioFileExtension) {
			continue
		}
		filePath := filepath.Join(dir, entry.Name())
		sc, err := ReadScenario(filePath)
		if err != nil {
			t.Fatalf("snapshotjournal: %v", err)
		}
		scenarios = append(scenarios, discovered{filePath: filePath, sc: sc})
	}

	sort.Slice(scenarios, func(i, j int) bool {
		return scenarios[i].sc.Name < scenarios[j].sc.Name
	})
	if len(scenarios) == 0 {
		t.Fatalf("snapshotjournal: no %s scenarios found under %q", ScenarioFileExtension, dir)
	}

	for _, item := range scenarios {
		t.Run(item.sc.Name, func(t *testing.T) {
			runLoadedFile(t, item.filePath, item.sc, configure)
		})
	}
}

func runLoadedFile(t *testing.T, filePath string, sc Scenario, configure func(t *testing.T, sc *Scenario)) *RunResult {
	t.Helper()

	if configure != nil {
		configure(t, &sc)
	}

	if !UpdateGoldenEnabled() {
		runSc := sc
		if runSc.Name == "" {
			runSc.Name = filePath
		}
		return Run(t, runSc)
	}

	runSc := sc
	runSc.Journal = nil
	res := Run(t, runSc)

	updated := sc
	updated.Journal = res.Requests
	if err := WriteScenario(filePath, updated); err != nil {
		t.Fatalf("snapshotjournal: failed to update scenario %q: %v", filePath, err)
	}
	reloaded, err := ReadScenario(filePath)
	if err != nil {
		t.Fatalf("snapshotjournal: failed to re-read updated scenario %q: %v", filePath, err)
	}

	normalizers := sc.Normalizers
	if normalizers == nil {
		normalizers = DefaultNormalizers()
	}
	verifyJournal(t, filePath, reloaded.Journal, res.Requests, normalizers)
	return res
}

// DecodeScenario parses a multipart/mixed scenario from r.
func DecodeScenario(r io.Reader) (Scenario, error) {
	br := bufio.NewReader(r)
	tp := textproto.NewReader(br)
	topHeader, err := tp.ReadMIMEHeader()
	if err != nil {
		return Scenario{}, fmt.Errorf("failed to read top-level MIME headers: %w", err)
	}

	contentType := topHeader.Get("Content-Type")
	if contentType == "" {
		return Scenario{}, fmt.Errorf("missing top-level Content-Type header")
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return Scenario{}, fmt.Errorf("invalid top-level Content-Type %q: %w", contentType, err)
	}
	if mediaType != "multipart/mixed" {
		return Scenario{}, fmt.Errorf("expected top-level Content-Type multipart/mixed, got %q", mediaType)
	}
	boundary := params["boundary"]
	if boundary == "" {
		return Scenario{}, fmt.Errorf("top-level Content-Type %q missing boundary parameter", contentType)
	}

	mr := multipart.NewReader(br, boundary)
	metaSeen := sets.New[string]()
	snapshotFS := fstest.MapFS{}
	var spec scenarioSpec
	sc := Scenario{
		Snapshot: snapshotFS,
		Journal:  []manifestclient.SerializedRequest{},
	}

	partIdx := 0
	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Scenario{}, fmt.Errorf("failed to read MIME part %d: %w", partIdx+1, err)
		}
		partIdx++

		body, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			return Scenario{}, fmt.Errorf("failed to read body of MIME part %d: %w", partIdx, err)
		}

		partCT := part.Header.Get("Content-Type")
		partMediaType := ""
		var partCTParams map[string]string
		if partCT != "" {
			partMediaType, partCTParams, err = mime.ParseMediaType(partCT)
			if err != nil {
				return Scenario{}, fmt.Errorf("MIME part %d has invalid Content-Type %q: %w", partIdx, partCT, err)
			}
		}

		contentLocation := strings.TrimSpace(part.Header.Get("Content-Location"))
		dispositionFilename := part.FileName()

		switch {
		case partMediaType == "application/http":
			if msgType := partCTParams["msgtype"]; msgType != "" && msgType != "request" {
				return Scenario{}, fmt.Errorf("MIME part %d has unsupported application/http msgtype %q", partIdx, msgType)
			}
			req, err := decodeHTTPMutation(body)
			if err != nil {
				return Scenario{}, fmt.Errorf("MIME part %d: %w", partIdx, err)
			}
			sc.Journal = append(sc.Journal, *req)

		case contentLocation != "":
			mgPath, err := mustGatherPathForInputPart(contentLocation, body)
			if err != nil {
				return Scenario{}, fmt.Errorf("MIME part %d (Content-Location %q): %w", partIdx, contentLocation, err)
			}
			if _, dup := snapshotFS[mgPath]; dup {
				return Scenario{}, fmt.Errorf("MIME part %d: duplicate input resource for %q", partIdx, contentLocation)
			}
			snapshotFS[mgPath] = &fstest.MapFile{Data: append([]byte(nil), body...)}

		case dispositionFilename != "":
			if metaSeen.Has(dispositionFilename) {
				return Scenario{}, fmt.Errorf("MIME part %d: duplicate metadata filename %q", partIdx, dispositionFilename)
			}
			metaSeen.Insert(dispositionFilename)
			if dispositionFilename == scenarioMetadataFilename {
				if err := yaml.Unmarshal(body, &spec); err != nil {
					return Scenario{}, fmt.Errorf("MIME part %d (%s): failed to parse scenario metadata: %w", partIdx, scenarioMetadataFilename, err)
				}
			}

		default:
			return Scenario{}, fmt.Errorf("MIME part %d must be application/http, specify Content-Location, or specify Content-Disposition filename", partIdx)
		}
	}

	sc.Name = strings.TrimSpace(spec.Name)
	sc.Description = spec.Description
	if spec.Now != nil {
		sc.Now = *spec.Now
	}
	sc.Controllers = spec.Controllers
	sc.ExpectSyncError = spec.ExpectSyncError
	return sc, nil
}

// WriteScenario serializes sc as a pure-LF multipart/mixed archive to filePath.
func WriteScenario(filePath string, sc Scenario) error {
	var buf bytes.Buffer
	if err := MarshalScenario(&buf, sc); err != nil {
		return err
	}
	if err := os.WriteFile(filePath, buf.Bytes(), 0644); err != nil {
		return fmt.Errorf("failed to write scenario %q: %w", filePath, err)
	}
	return nil
}

// MarshalScenario writes sc as a pure-LF multipart/mixed archive to w.
func MarshalScenario(w io.Writer, sc Scenario) error {
	lf := &lfWriter{w: w}
	mw := multipart.NewWriter(lf)
	if err := mw.SetBoundary(defaultBoundary); err != nil {
		return fmt.Errorf("failed to set multipart boundary: %w", err)
	}

	if _, err := fmt.Fprintf(lf, "MIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=%q\n\n", mw.Boundary()); err != nil {
		return err
	}

	if err := writeScenarioSpecPart(mw, sc); err != nil {
		return err
	}
	if err := writeSnapshotParts(mw, sc.Snapshot); err != nil {
		return err
	}
	if err := writeMutationParts(mw, sc.Journal); err != nil {
		return err
	}

	if err := mw.Close(); err != nil {
		return fmt.Errorf("failed to close multipart writer: %w", err)
	}
	return lf.Flush()
}

func writePart(mw *multipart.Writer, header textproto.MIMEHeader, body []byte) error {
	if bytes.Contains(body, []byte("--"+mw.Boundary())) {
		return fmt.Errorf("part body contains multipart boundary %q", "--"+mw.Boundary())
	}
	pw, err := mw.CreatePart(header)
	if err != nil {
		return fmt.Errorf("failed to create MIME part: %w", err)
	}
	if _, err := pw.Write(body); err != nil {
		return fmt.Errorf("failed to write MIME part body: %w", err)
	}
	return nil
}

func writeScenarioSpecPart(mw *multipart.Writer, sc Scenario) error {
	spec := scenarioSpec{
		Name:            sc.Name,
		Description:     sc.Description,
		Controllers:     sc.Controllers,
		ExpectSyncError: sc.ExpectSyncError,
	}
	if !sc.Now.IsZero() {
		now := sc.Now
		spec.Now = &now
	}
	if spec.Name == "" && spec.Description == "" && spec.Now == nil && len(spec.Controllers) == 0 && spec.ExpectSyncError == "" {
		return nil
	}
	specBytes, err := yaml.Marshal(spec)
	if err != nil {
		return fmt.Errorf("failed to marshal %s: %w", scenarioMetadataFilename, err)
	}
	return writePart(mw, textproto.MIMEHeader{
		"Content-Type":        {"application/yaml"},
		"Content-Disposition": {mime.FormatMediaType("inline", map[string]string{"filename": scenarioMetadataFilename})},
	}, specBytes)
}

func writeSnapshotParts(mw *multipart.Writer, snapshot fs.FS) error {
	if snapshot == nil {
		return nil
	}
	var files []string
	if err := fs.WalkDir(snapshot, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".yaml") {
			return nil
		}
		files = append(files, p)
		return nil
	}); err != nil {
		return fmt.Errorf("failed to walk Snapshot: %w", err)
	}
	sort.Strings(files)

	for _, rel := range files {
		raw, err := fs.ReadFile(snapshot, rel)
		if err != nil {
			return fmt.Errorf("failed to read Snapshot file %q: %w", rel, err)
		}
		contentLocation, err := contentLocationFromMustGatherPath(rel, raw)
		if err != nil {
			return err
		}
		if err := writePart(mw, textproto.MIMEHeader{
			"Content-Type":     {"application/yaml"},
			"Content-Location": {contentLocation},
		}, raw); err != nil {
			return err
		}
	}
	return nil
}

func writeMutationParts(mw *multipart.Writer, expected []manifestclient.SerializedRequest) error {
	controllerNames, byController := groupByController(expected)
	for _, ctrlName := range controllerNames {
		for _, req := range byController[ctrlName] {
			httpBytes, err := encodeHTTPMutation(req)
			if err != nil {
				return fmt.Errorf("failed to encode mutation %s: %w", req.StringID(), err)
			}
			if err := writePart(mw, textproto.MIMEHeader{
				"Content-Type": {"application/http; msgtype=request"},
			}, httpBytes); err != nil {
				return err
			}
		}
	}
	return nil
}

// lfWriter normalizes CRLF (\r\n) sequences emitted by multipart.Writer into LF
// (\n) while preserving lone CR bytes and handling splits across Write calls.
type lfWriter struct {
	w         io.Writer
	pendingCR bool
}

func (l *lfWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	out := make([]byte, 0, len(p)+1)
	for _, b := range p {
		if l.pendingCR {
			if b == '\n' {
				out = append(out, '\n')
				l.pendingCR = false
				continue
			}
			out = append(out, '\r')
			l.pendingCR = false
		}
		if b == '\r' {
			l.pendingCR = true
			continue
		}
		out = append(out, b)
	}
	if len(out) > 0 {
		if _, err := l.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (l *lfWriter) Flush() error {
	if l.pendingCR {
		l.pendingCR = false
		_, err := l.w.Write([]byte{'\r'})
		return err
	}
	return nil
}

func contentLocationFromMustGatherPath(rel string, raw []byte) (string, error) {
	var meta struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return "", fmt.Errorf("failed to parse apiVersion in Snapshot file %q: %w", rel, err)
	}
	gv, err := schema.ParseGroupVersion(meta.APIVersion)
	if err != nil || gv.Version == "" {
		return "", fmt.Errorf("Snapshot file %q has invalid apiVersion %q", rel, meta.APIVersion)
	}

	parts := strings.Split(rel, "/")
	switch {
	case len(parts) == 5 && parts[0] == "namespaces":
		ns, group, resource, file := parts[1], parts[2], parts[3], parts[4]
		name := strings.TrimSuffix(file, ".yaml")
		if group == "core" {
			return fmt.Sprintf("/api/%s/namespaces/%s/%s/%s", gv.Version, ns, resource, name), nil
		}
		return fmt.Sprintf("/apis/%s/%s/namespaces/%s/%s/%s", group, gv.Version, ns, resource, name), nil
	case len(parts) == 4 && parts[0] == "cluster-scoped-resources":
		group, resource, file := parts[1], parts[2], parts[3]
		name := strings.TrimSuffix(file, ".yaml")
		if group == "core" {
			return fmt.Sprintf("/api/%s/%s/%s", gv.Version, resource, name), nil
		}
		return fmt.Sprintf("/apis/%s/%s/%s/%s", group, gv.Version, resource, name), nil
	default:
		return "", fmt.Errorf("unsupported Snapshot file path %q", rel)
	}
}

func mustGatherPathForInputPart(contentLocation string, body []byte) (string, error) {
	clean := path.Clean(contentLocation)
	if !strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("Content-Location must start with '/': %q", contentLocation)
	}

	httpReq, err := http.NewRequest(http.MethodGet, "https://localhost"+clean, nil)
	if err != nil {
		return "", fmt.Errorf("invalid Kubernetes REST path: %w", err)
	}
	info, err := archiveRequestInfoResolver.NewRequestInfo(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed to resolve request info: %w", err)
	}
	if !info.IsResourceRequest || info.Resource == "" || info.Name == "" || len(info.Subresource) != 0 {
		return "", fmt.Errorf("Content-Location must identify a single Kubernetes resource (got %q)", contentLocation)
	}

	// Validate metadata.name and metadata.namespace in the YAML body against Content-Location.
	if len(bytes.TrimSpace(body)) > 0 {
		var metaObj struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(body, &metaObj); err != nil {
			return "", fmt.Errorf("failed to parse YAML input body: %w", err)
		}
		if metaObj.Metadata.Name != "" && metaObj.Metadata.Name != info.Name {
			return "", fmt.Errorf("body metadata.name %q does not match Content-Location name %q", metaObj.Metadata.Name, info.Name)
		}
		if metaObj.Metadata.Namespace != info.Namespace {
			return "", fmt.Errorf("body metadata.namespace %q does not match Content-Location namespace %q", metaObj.Metadata.Namespace, info.Namespace)
		}
	}

	group := info.APIGroup
	if group == "" {
		group = "core"
	}
	if info.Namespace != "" {
		return path.Join("namespaces", info.Namespace, group, info.Resource, info.Name+".yaml"), nil
	}
	return path.Join("cluster-scoped-resources", group, info.Resource, info.Name+".yaml"), nil
}

func encodeHTTPMutation(req manifestclient.SerializedRequest) ([]byte, error) {
	method, reqPath, contentType, err := requestLineForAction(req)
	if err != nil {
		return nil, err
	}

	if len(req.Options) > 0 {
		query, err := encodeOptionsToQuery(req.Action, req.Options)
		if err != nil {
			return nil, fmt.Errorf("failed to encode options: %w", err)
		}
		if query != "" {
			reqPath += "?" + query
		}
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s %s HTTP/1.1\n", method, reqPath)
	if contentType != "" {
		fmt.Fprintf(&buf, "Content-Type: %s\n", contentType)
	}
	if req.ControllerInstanceName != "" {
		fmt.Fprintf(&buf, "User-Agent: %s\n", req.ControllerInstanceName)
	}
	buf.WriteByte('\n')
	buf.Write(req.Body)
	return buf.Bytes(), nil
}

func decodeHTTPMutation(raw []byte) (*manifestclient.SerializedRequest, error) {
	br := bufio.NewReader(bytes.NewReader(raw))
	httpReq, err := http.ReadRequest(br)
	if err != nil {
		return nil, fmt.Errorf("failed to parse application/http request: %w", err)
	}

	var bodyBytes []byte
	if httpReq.ContentLength > 0 || len(httpReq.TransferEncoding) > 0 {
		bodyBytes, err = io.ReadAll(httpReq.Body)
		_ = httpReq.Body.Close()
	} else {
		// When Content-Length is omitted (normal in MIME-framed parts),
		// http.ReadRequest leaves the body unread in br.
		bodyBytes, err = io.ReadAll(br)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read application/http body: %w", err)
	}

	requestInfo, err := archiveRequestInfoResolver.NewRequestInfo(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Kubernetes request info: %w", err)
	}
	if !requestInfo.IsResourceRequest {
		return nil, fmt.Errorf("non-resource HTTP request %q is not supported", httpReq.URL.Path)
	}
	if len(requestInfo.Subresource) != 0 && requestInfo.Subresource != "status" {
		return nil, fmt.Errorf("subresource %q is not supported", requestInfo.Subresource)
	}

	contentType := strings.TrimSpace(httpReq.Header.Get("Content-Type"))
	action, patchType, err := actionFromRequest(requestInfo, contentType)
	if err != nil {
		return nil, err
	}

	optionsBytes, fieldManager, err := decodeOptionsFromQuery(action, httpReq.URL.Query())
	if err != nil {
		return nil, fmt.Errorf("failed to decode query options: %w", err)
	}

	name := requestInfo.Name
	generateName := ""
	kindType := schema.GroupVersionKind{}
	actionHasRuntimeObjectBody := action != manifestclient.ActionPatch && action != manifestclient.ActionPatchStatus
	if actionHasRuntimeObjectBody && len(bodyBytes) > 0 {
		jsonBytes, err := yaml.YAMLToJSON(bodyBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to convert body YAML to JSON: %w", err)
		}
		retObj, _, err := unstructured.UnstructuredJSONScheme.Decode(jsonBytes, nil, &unstructured.Unstructured{})
		if err != nil {
			return nil, fmt.Errorf("failed to decode body object: %w", err)
		}
		u := retObj.(*unstructured.Unstructured)
		kindType = u.GroupVersionKind()
		generateName = u.GetGenerateName()
		if action == manifestclient.ActionCreate {
			name = u.GetName()
		}
	}

	return &manifestclient.SerializedRequest{
		ActionMetadata: manifestclient.ActionMetadata{
			Action: action,
			ResourceMetadata: manifestclient.ResourceMetadata{
				ResourceType: schema.GroupVersionResource{
					Group:    requestInfo.APIGroup,
					Version:  requestInfo.APIVersion,
					Resource: requestInfo.Resource,
				},
				Namespace:    requestInfo.Namespace,
				Name:         name,
				GenerateName: generateName,
			},
			PatchType:              patchType,
			FieldManager:           fieldManager,
			ControllerInstanceName: strings.TrimSpace(httpReq.Header.Get("User-Agent")),
		},
		KindType: kindType,
		Options:  optionsBytes,
		Body:     bodyBytes,
	}, nil
}

func requestLineForAction(req manifestclient.SerializedRequest) (method, reqPath, contentType string, err error) {
	basePath := resourceBasePath(req.ResourceType, req.Namespace)

	switch req.Action {
	case manifestclient.ActionCreate:
		return http.MethodPost, basePath, "application/yaml", nil
	case manifestclient.ActionUpdate:
		return http.MethodPut, basePath + "/" + req.Name, "application/yaml", nil
	case manifestclient.ActionUpdateStatus:
		return http.MethodPut, basePath + "/" + req.Name + "/status", "application/yaml", nil
	case manifestclient.ActionApply:
		return http.MethodPatch, basePath + "/" + req.Name, string(types.ApplyPatchType), nil
	case manifestclient.ActionApplyStatus:
		return http.MethodPatch, basePath + "/" + req.Name + "/status", string(types.ApplyPatchType), nil
	case manifestclient.ActionPatch:
		pt := req.PatchType
		if pt == "" {
			pt = string(types.MergePatchType)
		}
		return http.MethodPatch, basePath + "/" + req.Name, pt, nil
	case manifestclient.ActionPatchStatus:
		pt := req.PatchType
		if pt == "" {
			pt = string(types.MergePatchType)
		}
		return http.MethodPatch, basePath + "/" + req.Name + "/status", pt, nil
	case manifestclient.ActionDelete:
		ct := ""
		if len(req.Body) > 0 {
			ct = "application/yaml"
		}
		return http.MethodDelete, basePath + "/" + req.Name, ct, nil
	default:
		return "", "", "", fmt.Errorf("unsupported action %q", req.Action)
	}
}

func resourceBasePath(gvr schema.GroupVersionResource, namespace string) string {
	var parts []string
	if gvr.Group == "" {
		parts = append(parts, "/api", gvr.Version)
	} else {
		parts = append(parts, "/apis", gvr.Group, gvr.Version)
	}
	if namespace != "" {
		parts = append(parts, "namespaces", namespace)
	}
	parts = append(parts, gvr.Resource)
	return strings.Join(parts, "/")
}

func actionFromRequest(info *apirequest.RequestInfo, contentType string) (manifestclient.Action, string, error) {
	switch {
	case info.Verb == "create" && len(info.Subresource) == 0:
		return manifestclient.ActionCreate, "", nil
	case info.Verb == "update" && len(info.Subresource) == 0:
		return manifestclient.ActionUpdate, "", nil
	case info.Verb == "update" && info.Subresource == "status":
		return manifestclient.ActionUpdateStatus, "", nil
	case info.Verb == "patch" && contentType == string(types.ApplyPatchType) && len(info.Subresource) == 0:
		return manifestclient.ActionApply, "", nil
	case info.Verb == "patch" && contentType == string(types.ApplyPatchType) && info.Subresource == "status":
		return manifestclient.ActionApplyStatus, "", nil
	case info.Verb == "patch" && len(info.Subresource) == 0:
		return manifestclient.ActionPatch, contentType, nil
	case info.Verb == "patch" && info.Subresource == "status":
		return manifestclient.ActionPatchStatus, contentType, nil
	case info.Verb == "delete" && len(info.Subresource) == 0:
		return manifestclient.ActionDelete, "", nil
	default:
		return "", "", fmt.Errorf("unsupported HTTP verb %q with subresource %q", info.Verb, info.Subresource)
	}
}

func newOptionsForAction(action manifestclient.Action) (runtime.Object, error) {
	switch action {
	case manifestclient.ActionCreate:
		return &metav1.CreateOptions{}, nil
	case manifestclient.ActionUpdate, manifestclient.ActionUpdateStatus:
		return &metav1.UpdateOptions{}, nil
	case manifestclient.ActionPatch, manifestclient.ActionPatchStatus, manifestclient.ActionApply, manifestclient.ActionApplyStatus:
		return &metav1.PatchOptions{}, nil
	case manifestclient.ActionDelete:
		return &metav1.DeleteOptions{}, nil
	default:
		return nil, fmt.Errorf("unsupported action %q for options", action)
	}
}

func encodeOptionsToQuery(action manifestclient.Action, optionsYAML []byte) (string, error) {
	opts, err := newOptionsForAction(action)
	if err != nil {
		return "", err
	}
	if err := yaml.Unmarshal(optionsYAML, opts); err != nil {
		return "", err
	}
	values, err := metainternalversionscheme.ParameterCodec.EncodeParameters(opts, metav1.SchemeGroupVersion)
	if err != nil {
		return "", err
	}
	return values.Encode(), nil
}

func decodeOptionsFromQuery(action manifestclient.Action, query map[string][]string) ([]byte, string, error) {
	opts, err := newOptionsForAction(action)
	if err != nil {
		return nil, "", err
	}
	if err := metainternalversionscheme.ParameterCodec.DecodeParameters(query, metav1.SchemeGroupVersion, opts); err != nil {
		return nil, "", err
	}

	fieldManager := ""
	if patchOpts, ok := opts.(*metav1.PatchOptions); ok {
		fieldManager = patchOpts.FieldManager
	}

	optionsBytes, err := yaml.Marshal(opts)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(string(optionsBytes)) == "{}" {
		optionsBytes = nil
	}
	return optionsBytes, fieldManager, nil
}
