package main

import (
	"flag"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stackitcloud/cluster-api-provider-stackit/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
)

func TestParseFlagsWithFeatureGatesAndExistingGoFlags(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, feature.Gates, feature.ExternallyManagedControlPlane, false)

	goFS := flag.NewFlagSet("test", flag.ContinueOnError)
	var metricsAddr string
	var enableLeaderElection bool
	goFS.StringVar(&metricsAddr, "metrics-bind-address", "0", "")
	goFS.BoolVar(&enableLeaderElection, "leader-elect", false, "")

	pfs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	bindFlags(pfs, goFS)

	if err := pfs.Parse([]string{
		"--leader-elect=true",
		"--metrics-bind-address=:9090",
		"--feature-gates=ExternallyManagedControlPlane=true",
	}); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}

	if !enableLeaderElection || metricsAddr != ":9090" {
		t.Fatalf("unexpected go flag values: leader=%v metrics=%q", enableLeaderElection, metricsAddr)
	}
	if !feature.Gates.Enabled(feature.ExternallyManagedControlPlane) {
		t.Fatal("expected ExternallyManagedControlPlane to be enabled after parsing --feature-gates")
	}
}
