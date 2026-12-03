package feature_test

import (
	"testing"

	"github.com/stackitcloud/cluster-api-provider-stackit/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
)

func TestExternallyManagedControlPlaneDefaultAndParsing(t *testing.T) {
	if feature.Gates.Enabled(feature.ExternallyManagedControlPlane) {
		t.Fatal("expected ExternallyManagedControlPlane to be disabled by default")
	}

	gatesCopy := feature.MutableGates.DeepCopy()
	if err := gatesCopy.Set("UnknownGate=true"); err == nil {
		t.Fatal("expected error for unknown feature gate")
	}
	if err := gatesCopy.Set("ExternallyManagedControlPlane=notabool"); err == nil {
		t.Fatal("expected error for non-boolean feature gate value")
	}

	featuregatetesting.SetFeatureGateDuringTest(t, feature.Gates, feature.ExternallyManagedControlPlane, true)
	if !feature.Gates.Enabled(feature.ExternallyManagedControlPlane) {
		t.Fatal("expected ExternallyManagedControlPlane to be enabled during override")
	}
}
