package test

import (
	"os"
	"strings"
	"testing"

	"github.com/ghodss/yaml"
	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/api/features"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/cmd/render"
	"github.com/openshift/library-go/pkg/assets"
)

func TestYamlCorrectness(t *testing.T) {
	readAllYaml("../../manifests/", t)
	readAllYaml("../../bindata/", t)
}

func TestDeploymentManifestsInSync(t *testing.T) {
	const (
		basePath              = "../../manifests/0000_20_kube-apiserver-operator_06_deployment.yaml"
		pkiPath               = "../../manifests/0000_20_kube-apiserver-operator_06_deployment-pki.yaml"
		featureGateAnnotation = "release.openshift.io/feature-gate"
		featureSetAnnotation  = "release.openshift.io/feature-set"
		operatorContainerName = "kube-apiserver-operator"
		pkiContainerName      = "pki-controller-manager"
	)

	loadDeployment := func(path string) *appsv1.Deployment {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("failed to read %q: %v", path, err)
		}
		var dep appsv1.Deployment
		if err := yaml.Unmarshal(raw, &dep); err != nil {
			t.Fatalf("failed to unmarshal %q: %v", path, err)
		}
		return &dep
	}

	baseDep := loadDeployment(basePath)
	pkiDep := loadDeployment(pkiPath)

	wantGate := string(features.FeatureGateClusterWideCertRotation)
	if got := baseDep.Annotations[featureGateAnnotation]; got != "-"+wantGate {
		t.Fatalf("%s: expected annotation %s=%q, got %q", basePath, featureGateAnnotation, "-"+wantGate, got)
	}
	if got := pkiDep.Annotations[featureGateAnnotation]; got != wantGate {
		t.Fatalf("%s: expected annotation %s=%q, got %q", pkiPath, featureGateAnnotation, wantGate, got)
	}
	for path, dep := range map[string]*appsv1.Deployment{basePath: baseDep, pkiPath: pkiDep} {
		if _, hasSet := dep.Annotations[featureSetAnnotation]; hasSet {
			t.Fatalf("%s: must not specify %s alongside %s", path, featureSetAnnotation, featureGateAnnotation)
		}
	}

	for _, c := range baseDep.Spec.Template.Spec.Containers {
		if c.Name == pkiContainerName {
			t.Fatalf("%s: must not contain %q sidecar container", basePath, pkiContainerName)
		}
	}

	var (
		operatorImage string
		pkiContainer  *corev1.Container
		pkiStripped   = pkiDep.DeepCopy()
		kept          []corev1.Container
	)
	for i := range pkiDep.Spec.Template.Spec.Containers {
		c := pkiDep.Spec.Template.Spec.Containers[i]
		switch c.Name {
		case operatorContainerName:
			operatorImage = c.Image
			kept = append(kept, c)
		case pkiContainerName:
			cCopy := c
			pkiContainer = &cCopy
		default:
			kept = append(kept, c)
		}
	}
	if pkiContainer == nil {
		t.Fatalf("%s: missing expected %q sidecar container", pkiPath, pkiContainerName)
	}
	if operatorImage == "" {
		t.Fatalf("%s: missing expected %q container image", pkiPath, operatorContainerName)
	}
	if pkiContainer.Image != operatorImage {
		t.Fatalf("%s: %q image %q does not match %q image %q", pkiPath, pkiContainerName, pkiContainer.Image, operatorContainerName, operatorImage)
	}

	baseNormalized := baseDep.DeepCopy()
	delete(baseNormalized.Annotations, featureGateAnnotation)
	delete(pkiStripped.Annotations, featureGateAnnotation)
	pkiStripped.Spec.Template.Spec.Containers = kept

	if diff := cmp.Diff(baseNormalized, pkiStripped); diff != "" {
		t.Fatalf("deployment manifests %s and %s have drifted (-base +pki):\n%s", basePath, pkiPath, diff)
	}
}

func readAllYaml(path string, t *testing.T) {
	// TODO: validate also recovery manifest but they take different template and are covered by unit tests
	manifests, err := assets.New(path, render.TemplateData{}, nil, func(path string, info os.FileInfo) (bool, error) {
		ok, err := assets.OnlyYaml(path, info)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}

		// the dashboard is a ConfigMap yaml but it has an embedded json in data that causes the reader to fail.
		if strings.HasSuffix(info.Name(), "api_performance_dashboard.yaml") {
			return false, nil
		}
		// there is an alert message containing $labels strings that cause the reader to fail.
		if strings.HasSuffix(info.Name(), "servicemonitor-apiserver.yaml") {
			return false, nil
		}
		// there is an alert message containing $labels strings that cause the reader to fail.
		if strings.HasSuffix(info.Name(), "kube-apiserver-down.yaml") {
			return false, nil
		}
		// there is an alert message containing $labels strings that cause the reader to fail.
		if strings.HasSuffix(info.Name(), "api-usage.yaml") {
			return false, nil
		}
		// there is an alert message containing $labels strings that cause the reader to fail.
		if strings.HasSuffix(info.Name(), "podsecurity-violations.yaml") {
			return false, nil
		}
		// the kas's pod manifest contains go template values and fails compilation
		if strings.HasSuffix(info.Name(), "pod.yaml") {
			return false, nil
		}

		return true, nil

	})
	if err != nil {
		t.Errorf("Unexpected error reading manifests from %s: %v", path, err)
	}
	t.Logf("Found %d manifests in %s", len(manifests), path)
	for _, m := range manifests {
		contents := make(map[string]interface{})
		t.Logf("Checking %s...", m.Name)

		// drop Golang template directive on a complete line
		lines := []string{}
		for _, l := range strings.Split(string(m.Data), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "${") && !strings.HasPrefix(strings.TrimSpace(l), "{{") {
				lines = append(lines, l)
			}
		}

		if err := yaml.Unmarshal(m.Data, &contents); err != nil {
			t.Errorf("Unexpected error unmarshaling %s: %v", m.Name, err)
		}
	}
}
