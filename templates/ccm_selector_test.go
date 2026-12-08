package templates_test

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/yaml"
	addonsv1 "sigs.k8s.io/cluster-api/api/addons/v1beta2"
)

const ccmOptInLabel = "cluster-api-provider-stackit/cloud-provider-stackit"

type ccmSelection struct {
	cluster     metav1.ObjectMeta
	resourceSet addonsv1.ClusterResourceSet
}

func TestCCMResourceSetsSelectOnlyTheirCluster(t *testing.T) {
	paths, err := filepath.Glob("cluster-template*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no shipped cluster templates found")
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			clusters := []ccmSelection{
				readCCMSelection(t, string(source), "east"),
				readCCMSelection(t, string(source), "west"),
			}
			for _, own := range clusters {
				if got := own.cluster.Labels[ccmOptInLabel]; got != "scoped" {
					t.Errorf("Cluster %q CCM opt-in = %q, want %q", own.cluster.Name, got, "scoped")
				}
				assertCCMResourceSetSelection(t, own, clusters)
			}
		})
	}
}

func readCCMSelection(t *testing.T, source, name string) ccmSelection {
	t.Helper()

	rendered := strings.NewReplacer("${CLUSTER_NAME}", name, "${NAMESPACE}", "shared").Replace(source)
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered), 4096)
	var result ccmSelection
	for {
		var object addonsv1.ClusterResourceSet
		if err := decoder.Decode(&object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("read template for Cluster %q: %v", name, err)
		}
		switch object.Kind {
		case "Cluster":
			if result.cluster.Name != "" {
				t.Fatalf("multiple Cluster objects for %q", name)
			}
			result.cluster = object.ObjectMeta
		case "ClusterResourceSet":
			if result.resourceSet.Name != "" {
				t.Fatalf("multiple ClusterResourceSet objects for %q", name)
			}
			result.resourceSet = object
		}
	}

	if result.cluster.Name != name || result.cluster.Namespace != "shared" || result.resourceSet.Namespace != "shared" {
		t.Fatalf("want Cluster %q and its resource set in shared, got Cluster %s/%s and set %s/%s",
			name, result.cluster.Namespace, result.cluster.Name, result.resourceSet.Namespace, result.resourceSet.Name)
	}
	return result
}

func assertCCMResourceSetSelection(t *testing.T, own ccmSelection, clusters []ccmSelection) {
	t.Helper()

	selector, err := metav1.LabelSelectorAsSelector(&own.resourceSet.Spec.ClusterSelector)
	if err != nil {
		t.Fatalf("resource set %s selector: %v", own.resourceSet.Name, err)
	}
	for _, candidate := range clusters {
		matched := selector.Matches(labels.Set(candidate.cluster.Labels))
		if want := candidate.cluster.Name == own.cluster.Name; matched != want {
			t.Errorf("resource set %s matches Cluster %s = %t, want %t",
				own.resourceSet.Name, candidate.cluster.Name, matched, want)
		}
	}

	optedOut := maps.Clone(own.cluster.Labels)
	delete(optedOut, ccmOptInLabel)
	if selector.Matches(labels.Set(optedOut)) {
		t.Errorf("resource set %s still matches Cluster %s after CCM opt-out",
			own.resourceSet.Name, own.cluster.Name)
	}

	sourceName := own.cluster.Name + "-cloud-provider-stackit"
	if want := sourceName + "-scoped"; own.resourceSet.Name != want {
		t.Errorf("resource set name = %q, want %q", own.resourceSet.Name, want)
	}
	wantResources := []addonsv1.ResourceRef{{Kind: "Secret", Name: sourceName}}
	if got := own.resourceSet.Spec.Resources; !slices.Equal(got, wantResources) {
		t.Errorf("resource set %s sources = %v, want %v", own.resourceSet.Name, got, wantResources)
	}
}
