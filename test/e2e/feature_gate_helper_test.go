//go:build e2e
// +build e2e

/*
Copyright 2026.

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

package e2e

import (
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"testing"
)

func TestEnableControllerFeatureGateRestoresArgsOnRolloutFailure(t *testing.T) {
	var patchedArgs [][]string
	var cleanups []func() error
	rolloutCalls := 0

	fakeRun := func(cmd *exec.Cmd) (string, error) {
		args := cmd.Args
		if len(args) >= 4 && args[3] == "get" {
			return `{"spec":{"template":{"spec":{"containers":[{"name":"manager","args":["--leader-elect"]}]}}}}`, nil
		}
		if len(args) >= 4 && args[3] == "patch" {
			var payload struct {
				Spec struct {
					Template struct {
						Spec struct {
							Containers []struct {
								Args []string `json:"args"`
							} `json:"containers"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			}
			if err := json.Unmarshal([]byte(args[len(args)-1]), &payload); err != nil {
				t.Fatalf("failed to parse patch payload: %v", err)
			}
			patchedArgs = append(patchedArgs, payload.Spec.Template.Spec.Containers[0].Args)
			return "", nil
		}
		if len(args) >= 2 && args[1] == "rollout" {
			rolloutCalls++
			if rolloutCalls == 1 {
				return "", errors.New("rollout timed out")
			}
			return "", nil
		}
		t.Fatalf("unexpected command: %v", args)
		return "", nil
	}

	err := enableControllerFeatureGateWith("capstk-system", "capstk-controller-manager", "ControlPlaneSelfAwareness", fakeRun, func(fn func() error) {
		cleanups = append(cleanups, fn)
	})
	if err == nil {
		t.Fatal("expected rollout error, got nil")
	}
	if len(cleanups) != 1 {
		t.Fatalf("expected cleanup to be registered before rollout failure, got %d cleanups", len(cleanups))
	}

	for _, fn := range cleanups {
		if err := fn(); err != nil {
			t.Fatalf("unexpected cleanup error: %v", err)
		}
	}

	if len(patchedArgs) != 2 {
		t.Fatalf("expected 2 patch calls (enable + restore), got %d", len(patchedArgs))
	}
	wantEnabled := []string{"--leader-elect", "--feature-gates=ControlPlaneSelfAwareness=true"}
	if !reflect.DeepEqual(patchedArgs[0], wantEnabled) {
		t.Fatalf("first patch args = %v, want %v", patchedArgs[0], wantEnabled)
	}
	wantRestored := []string{"--leader-elect"}
	if !reflect.DeepEqual(patchedArgs[1], wantRestored) {
		t.Fatalf("restored patch args = %v, want %v", patchedArgs[1], wantRestored)
	}
}
