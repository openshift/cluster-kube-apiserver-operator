// Package snapshotjournal provides an in-process snapshot-and-journal test
// harness for OpenShift / library-go controllers.
//
// The harness substitutes the Kubernetes API server at the http.RoundTripper
// boundary using github.com/openshift/library-go/pkg/manifestclient:
//
//   - Reads (GET/LIST) are served from a frozen snapshot.
//   - Watches succeed silently so informer caches remain immutable after their
//     initial list.
//   - Writes (CREATE/UPDATE/PATCH/APPLY/DELETE) are not applied; they are
//     recorded into a mutation journal and compared against expected mutations
//     in the scenario archive.
//
// Ordering semantics:
//
//   - Within a single controller's Sync(), the exact chronological order of
//     CRUD operations (from manifestclient's RequestNumber) is preserved and
//     asserted, because imperative Create/Update/Patch/Delete sequences are
//     order-sensitive.
//   - Across distinct controllers, journals are grouped deterministically by
//     controllerInstanceName, because independent controllers run concurrently
//     in production and have no guaranteed relative interleaving.
//
// Scenario archive format:
//
// Each checked-in scenario is a single RFC 2046 multipart/mixed file (*.mime):
//
//   - Scenario metadata (optional): Content-Type: application/yaml and
//     Content-Disposition: inline; filename="scenario.yaml" (specifying name,
//     description, now, controllers, and expectSyncError).
//   - Input snapshot resources: Content-Type: application/yaml and
//     Content-Location: /api/... or /apis/... (Kubernetes REST path).
//   - Expected mutations: Content-Type: application/http; msgtype=request with
//     the normalized HTTP/1.1 request (method, REST path + encoded options
//     query, Content-Type, User-Agent carrying controllerInstanceName, and YAML
//     body). Zero-mutation scenarios omit application/http parts.
//
// This package is deliberately operator- and controller-agnostic. Controller-
// specific tests supply only their scenario fixtures (testdata/<scenario>.mime)
// and an Assemble callback that builds their informers and controllers against
// the harness-provided Env (HTTP client, REST config, fake clock, in-memory
// event recorder).
//
// To regenerate expected mutations in scenario archives after intentional
// changes:
//
//	go test ./path/to/pkg -update
//
// Then re-run without -update to verify deterministic reproduction.
package snapshotjournal
