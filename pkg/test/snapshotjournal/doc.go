// Package snapshotjournal provides an in-process snapshot-and-journal test
// harness for OpenShift / library-go controllers.
//
// The harness substitutes the Kubernetes API server at the http.RoundTripper
// boundary using github.com/openshift/library-go/pkg/manifestclient:
//
//   - Reads (GET/LIST) are served from a frozen must-gather-layout directory
//     (input-dir/).
//   - Watches succeed silently so informer caches remain immutable after their
//     initial list.
//   - Writes (CREATE/UPDATE/PATCH/APPLY/DELETE) are not applied; they are
//     recorded into a mutation journal and compared against a checked-in
//     golden directory (expected-output/).
//
// Ordering semantics:
//
//   - Within a single controller's Sync(), the exact chronological order of
//     CRUD operations (from manifestclient's RequestNumber) is preserved and
//     asserted, because imperative Create/Update/Patch/Delete sequences are
//     order-sensitive.
//   - Across distinct controllers, journals are grouped canonically by
//     controllerInstanceName, because independent controllers run concurrently
//     in production and have no guaranteed relative interleaving.
//
// Golden directory layout:
//
//	expected-output/
//	  <controllerInstanceName>/
//	    0001-<Action>-<group>-<resource>-[<namespace>-]<name>/
//	      metadata.yaml
//	      body.yaml
//	      options.yaml   (present only when non-empty)
//
// This package is deliberately operator- and controller-agnostic. Controller-
// specific tests supply only their scenario fixtures (testdata/<scenario>/)
// and an Assemble callback that builds their informers and controllers against
// the harness-provided Env (HTTP client, REST config, fake clock, in-memory
// event recorder).
//
// To regenerate golden expected-output directories after intentional changes:
//
//	go test ./path/to/pkg -update
//
// Then re-run without -update to verify deterministic reproduction.
package snapshotjournal
