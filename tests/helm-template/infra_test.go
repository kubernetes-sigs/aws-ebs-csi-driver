/*
Copyright 2025 The Kubernetes Authors.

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

package helmtemplate

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestInfra(t *testing.T) {
	resources := renderChart(t, "infra")
	want := loadValuesMap(t, "infra")
	deploy := mustFind(t, resources, "Deployment", "ebs-csi-controller")
	dSpec := nested(t, deploy, "spec")
	cPS := podSpec(t, deploy)
	ebsPlugin := findContainer(t, cPS, "ebs-plugin")

	ds := mustFind(t, resources, "DaemonSet", "ebs-csi-node")
	dsSpec := nested(t, ds, "spec")
	nPS := podSpec(t, ds)
	nodePlugin := findContainer(t, nPS, "ebs-plugin")

	t.Run("controllerReplicaCount", func(t *testing.T) {
		wantReplicas, _ := nestedFloat(want, "controller", "replicaCount")
		replicas, ok := nestedFloat(dSpec, "replicas")
		if !ok || replicas != wantReplicas {
			t.Errorf("replicas: got %v, want %v", replicas, wantReplicas)
		}
	})

	t.Run("controllerPriorityClassName", func(t *testing.T) {
		wantPC, _ := nestedString(want, "controller", "priorityClassName")
		if cPS["priorityClassName"] != wantPC {
			t.Errorf("controller priorityClassName: got %v, want %s", cPS["priorityClassName"], wantPC)
		}
	})

	t.Run("controllerResources", func(t *testing.T) {
		wantCPU, _ := nestedString(want, "controller", "resources", "requests", "cpu")
		wantMem, _ := nestedString(want, "controller", "resources", "limits", "memory")
		res := nested(t, ebsPlugin, "resources")
		cpu, _ := nestedString(res, "requests", "cpu")
		mem, _ := nestedString(res, "limits", "memory")
		if cpu != wantCPU {
			t.Errorf("controller cpu request: got %s, want %s", cpu, wantCPU)
		}
		if mem != wantMem {
			t.Errorf("controller memory limit: got %s, want %s", mem, wantMem)
		}
	})

	t.Run("controllerPodAnnotations", func(t *testing.T) {
		wantAnns := nested(t, want, "controller", "podAnnotations")
		tmpl := nested(t, deploy, "spec", "template", "metadata")
		ann := nested(t, tmpl, "annotations")
		for k, v := range wantAnns {
			if ann[k] != v {
				t.Errorf("controller pod annotation %q: got %v, want %v", k, ann[k], v)
			}
		}
	})

	t.Run("controllerPodLabels", func(t *testing.T) {
		wantLabels := nested(t, want, "controller", "podLabels")
		tmpl := nested(t, deploy, "spec", "template", "metadata")
		labels := nested(t, tmpl, "labels")
		for k, v := range wantLabels {
			if labels[k] != v {
				t.Errorf("controller pod label %q: got %v, want %v", k, labels[k], v)
			}
		}
	})

	t.Run("controllerDeploymentAnnotations", func(t *testing.T) {
		wantAnns := nested(t, want, "controller", "deploymentAnnotations")
		meta := nested(t, deploy, "metadata")
		ann := nested(t, meta, "annotations")
		for k, v := range wantAnns {
			if ann[k] != v {
				t.Errorf("deployment annotation %q: got %v, want %v", k, ann[k], v)
			}
		}
	})

	t.Run("controllerRevisionHistoryLimit", func(t *testing.T) {
		wantRHL, _ := nestedFloat(want, "controller", "revisionHistoryLimit")
		rhl, ok := nestedFloat(dSpec, "revisionHistoryLimit")
		if !ok || rhl != wantRHL {
			t.Errorf("revisionHistoryLimit: got %v, want %v", rhl, wantRHL)
		}
	})

	t.Run("controllerTopologySpreadConstraints", func(t *testing.T) {
		wantTSCs := nestedSlice(t, want, "controller", "topologySpreadConstraints")
		if len(wantTSCs) == 0 {
			t.Fatal("values file has no topologySpreadConstraints")
		}
		wantKey := mustObj(t, wantTSCs[0])["topologyKey"]
		tscs := nestedSlice(t, cPS, "topologySpreadConstraints")
		if len(tscs) == 0 {
			t.Fatal("no topologySpreadConstraints in render")
		}
		if got := mustObj(t, tscs[0])["topologyKey"]; got != wantKey {
			t.Errorf("topologyKey: got %v, want %v", got, wantKey)
		}
	})

	t.Run("controllerSecurityContext", func(t *testing.T) {
		wantSC := nested(t, want, "controller", "securityContext")
		sc := nested(t, cPS, "securityContext")
		for k, v := range wantSC {
			if sc[k] != v {
				t.Errorf("controller securityContext.%s: got %v, want %v", k, sc[k], v)
			}
		}
	})

	t.Run("controllerContainerSecurityContext", func(t *testing.T) {
		wantSC := nested(t, want, "controller", "containerSecurityContext")
		sc := nested(t, ebsPlugin, "securityContext")
		for k, v := range wantSC {
			if sc[k] != v {
				t.Errorf("ebs-plugin securityContext.%s: got %v, want %v", k, sc[k], v)
			}
		}
	})

	t.Run("controllerUpdateStrategy", func(t *testing.T) {
		wantType, _ := nestedString(want, "controller", "updateStrategy", "type")
		strategy := nested(t, dSpec, "strategy")
		if strategy["type"] != wantType {
			t.Errorf("strategy type: got %v, want %s", strategy["type"], wantType)
		}
	})

	t.Run("controllerEnv", func(t *testing.T) {
		wantEnvs := nestedSlice(t, want, "controller", "env")
		envs := nestedSlice(t, ebsPlugin, "env")
		for _, we := range wantEnvs {
			wm := mustObj(t, we)
			var found bool
			for _, e := range envs {
				em := mustObj(t, e)
				if em["name"] == wm["name"] && em["value"] == wm["value"] {
					found = true
				}
			}
			if !found {
				t.Errorf("controller should have env %v=%v", wm["name"], wm["value"])
			}
		}
	})

	t.Run("controllerVolumes", func(t *testing.T) {
		wantVols := nestedSlice(t, want, "controller", "volumes")
		vols := nestedSlice(t, cPS, "volumes")
		for _, wv := range wantVols {
			wantName := mustObj(t, wv)["name"]
			var found bool
			for _, v := range vols {
				if mustObj(t, v)["name"] == wantName {
					found = true
				}
			}
			if !found {
				t.Errorf("controller should have volume %v", wantName)
			}
		}
	})

	t.Run("controllerVolumeMounts", func(t *testing.T) {
		wantMounts := nestedSlice(t, want, "controller", "volumeMounts")
		mounts := nestedSlice(t, ebsPlugin, "volumeMounts")
		for _, wm := range wantMounts {
			wmObj := mustObj(t, wm)
			var found bool
			for _, m := range mounts {
				mm := mustObj(t, m)
				if mm["name"] == wmObj["name"] && mm["mountPath"] == wmObj["mountPath"] {
					found = true
				}
			}
			if !found {
				t.Errorf("controller should have mount %v at %v", wmObj["name"], wmObj["mountPath"])
			}
		}
	})

	t.Run("controllerDnsConfig", func(t *testing.T) {
		wantNS := nestedSlice(t, want, "controller", "dnsConfig", "nameservers")
		got := nestedSlice(t, cPS, "dnsConfig", "nameservers")
		for _, wn := range wantNS {
			var found bool
			for _, n := range got {
				if n == wn {
					found = true
				}
			}
			if !found {
				t.Errorf("controller dnsConfig should have nameserver %v", wn)
			}
		}
	})

	t.Run("controllerInitContainers", func(t *testing.T) {
		wantInits := nestedSlice(t, want, "controller", "initContainers")
		inits := nestedSlice(t, cPS, "initContainers")
		for _, wi := range wantInits {
			wantName := mustObj(t, wi)["name"]
			var found bool
			for _, c := range inits {
				if mustObj(t, c)["name"] == wantName {
					found = true
				}
			}
			if !found {
				t.Errorf("controller should have init container %v", wantName)
			}
		}
	})

	t.Run("controllerTolerations", func(t *testing.T) {
		wantTols := nestedSlice(t, want, "controller", "tolerations")
		tols := nestedSlice(t, cPS, "tolerations")
		for _, wt := range wantTols {
			wtObj := mustObj(t, wt)
			var found bool
			for _, tol := range tols {
				tm := mustObj(t, tol)
				if tm["key"] == wtObj["key"] && tm["value"] == wtObj["value"] && tm["effect"] == wtObj["effect"] {
					found = true
				}
			}
			if !found {
				t.Errorf("controller should have toleration key=%v value=%v effect=%v",
					wtObj["key"], wtObj["value"], wtObj["effect"])
			}
		}
	})

	t.Run("controllerAdditionalArgs", func(t *testing.T) {
		wantArgs := nestedSlice(t, want, "controller", "additionalArgs")
		for _, a := range wantArgs {
			if !hasArg(ebsPlugin, mustString(t, a)) {
				t.Errorf("controller should have arg %q", a)
			}
		}
	})

	t.Run("nameOverride", func(t *testing.T) {
		wantName, _ := nestedString(want, "nameOverride")
		meta := nested(t, deploy, "metadata")
		labels := nested(t, meta, "labels")
		if labels["app.kubernetes.io/name"] != wantName {
			t.Errorf("app.kubernetes.io/name: got %v, want %s", labels["app.kubernetes.io/name"], wantName)
		}
	})

	t.Run("imagePullPolicy", func(t *testing.T) {
		wantPolicy, _ := nestedString(want, "image", "pullPolicy")
		if ebsPlugin["imagePullPolicy"] != wantPolicy {
			t.Errorf("ebs-plugin imagePullPolicy: got %v, want %s", ebsPlugin["imagePullPolicy"], wantPolicy)
		}
	})

	t.Run("customLabels/controller", func(t *testing.T) {
		wantLabels := nested(t, want, "customLabels")
		meta := nested(t, deploy, "metadata")
		labels := nested(t, meta, "labels")
		for k, v := range wantLabels {
			if labels[k] != v {
				t.Errorf("controller label %q: got %v, want %v", k, labels[k], v)
			}
		}
	})

	// --- Node DaemonSet assertions ---

	t.Run("nodePriorityClassName", func(t *testing.T) {
		wantPC, _ := nestedString(want, "node", "priorityClassName")
		if nPS["priorityClassName"] != wantPC {
			t.Errorf("node priorityClassName: got %v, want %s", nPS["priorityClassName"], wantPC)
		}
	})

	t.Run("nodeResources", func(t *testing.T) {
		wantCPU, _ := nestedString(want, "node", "resources", "requests", "cpu")
		wantMem, _ := nestedString(want, "node", "resources", "limits", "memory")
		res := nested(t, nodePlugin, "resources")
		cpu, _ := nestedString(res, "requests", "cpu")
		mem, _ := nestedString(res, "limits", "memory")
		if cpu != wantCPU {
			t.Errorf("node cpu request: got %s, want %s", cpu, wantCPU)
		}
		if mem != wantMem {
			t.Errorf("node memory limit: got %s, want %s", mem, wantMem)
		}
	})

	t.Run("nodePodAnnotations", func(t *testing.T) {
		wantAnns := nested(t, want, "node", "podAnnotations")
		tmpl := nested(t, ds, "spec", "template", "metadata")
		ann := nested(t, tmpl, "annotations")
		for k, v := range wantAnns {
			if ann[k] != v {
				t.Errorf("node pod annotation %q: got %v, want %v", k, ann[k], v)
			}
		}
	})

	t.Run("nodeDaemonSetAnnotations", func(t *testing.T) {
		wantAnns := nested(t, want, "node", "daemonSetAnnotations")
		meta := nested(t, ds, "metadata")
		ann := nested(t, meta, "annotations")
		for k, v := range wantAnns {
			if ann[k] != v {
				t.Errorf("daemonset annotation %q: got %v, want %v", k, ann[k], v)
			}
		}
	})

	t.Run("nodeRevisionHistoryLimit", func(t *testing.T) {
		wantRHL, _ := nestedFloat(want, "node", "revisionHistoryLimit")
		rhl, ok := nestedFloat(dsSpec, "revisionHistoryLimit")
		if !ok || rhl != wantRHL {
			t.Errorf("node revisionHistoryLimit: got %v, want %v", rhl, wantRHL)
		}
	})

	t.Run("nodeSecurityContext", func(t *testing.T) {
		// infra.yaml doesn't set node.securityContext, just assert it renders.
		if nPS["securityContext"] == nil {
			t.Error("node should have securityContext")
		}
	})

	t.Run("nodeUpdateStrategy", func(t *testing.T) {
		wantType, _ := nestedString(want, "node", "updateStrategy", "type")
		strategy := nested(t, dsSpec, "updateStrategy")
		if strategy["type"] != wantType {
			t.Errorf("node updateStrategy: got %v, want %s", strategy["type"], wantType)
		}
	})

	t.Run("nodeEnv", func(t *testing.T) {
		wantEnvs := nestedSlice(t, want, "node", "env")
		envs := nestedSlice(t, nodePlugin, "env")
		for _, we := range wantEnvs {
			wm := mustObj(t, we)
			var found bool
			for _, e := range envs {
				em := mustObj(t, e)
				if em["name"] == wm["name"] && em["value"] == wm["value"] {
					found = true
				}
			}
			if !found {
				t.Errorf("node should have env %v=%v", wm["name"], wm["value"])
			}
		}
	})

	t.Run("nodeVolumes", func(t *testing.T) {
		wantVols := nestedSlice(t, want, "node", "volumes")
		vols := nestedSlice(t, nPS, "volumes")
		for _, wv := range wantVols {
			wantName := mustObj(t, wv)["name"]
			var found bool
			for _, v := range vols {
				if mustObj(t, v)["name"] == wantName {
					found = true
				}
			}
			if !found {
				t.Errorf("node should have volume %v", wantName)
			}
		}
	})

	t.Run("nodeVolumeMounts", func(t *testing.T) {
		wantMounts := nestedSlice(t, want, "node", "volumeMounts")
		mounts := nestedSlice(t, nodePlugin, "volumeMounts")
		for _, wm := range wantMounts {
			wmObj := mustObj(t, wm)
			var found bool
			for _, m := range mounts {
				mm := mustObj(t, m)
				if mm["name"] == wmObj["name"] && mm["mountPath"] == wmObj["mountPath"] {
					found = true
				}
			}
			if !found {
				t.Errorf("node should have mount %v at %v", wmObj["name"], wmObj["mountPath"])
			}
		}
	})

	t.Run("nodeAdditionalArgs", func(t *testing.T) {
		wantArgs := nestedSlice(t, want, "node", "additionalArgs")
		for _, a := range wantArgs {
			if !hasArg(nodePlugin, mustString(t, a)) {
				t.Errorf("node should have arg %q", a)
			}
		}
	})

	t.Run("nodeDnsConfig", func(t *testing.T) {
		wantNS := nestedSlice(t, want, "node", "dnsConfig", "nameservers")
		got := nestedSlice(t, nPS, "dnsConfig", "nameservers")
		for _, wn := range wantNS {
			var found bool
			for _, n := range got {
				if n == wn {
					found = true
				}
			}
			if !found {
				t.Errorf("node dnsConfig should have nameserver %v", wn)
			}
		}
	})

	t.Run("nodeInitContainers", func(t *testing.T) {
		wantInits := nestedSlice(t, want, "node", "initContainers")
		inits := nestedSlice(t, nPS, "initContainers")
		for _, wi := range wantInits {
			wantName := mustObj(t, wi)["name"]
			var found bool
			for _, c := range inits {
				if mustObj(t, c)["name"] == wantName {
					found = true
				}
			}
			if !found {
				t.Errorf("node should have init container %v", wantName)
			}
		}
	})

	t.Run("nodeTolerations", func(t *testing.T) {
		wantTols := nestedSlice(t, want, "node", "tolerations")
		tols := nestedSlice(t, nPS, "tolerations")
		for _, wt := range wantTols {
			wtObj := mustObj(t, wt)
			var found bool
			for _, tol := range tols {
				tm := mustObj(t, tol)
				if tm["key"] == wtObj["key"] && tm["value"] == wtObj["value"] {
					found = true
				}
			}
			if !found {
				t.Errorf("node should have toleration key=%v value=%v", wtObj["key"], wtObj["value"])
			}
		}
	})

	t.Run("customLabels/node", func(t *testing.T) {
		wantLabels := nested(t, want, "customLabels")
		meta := nested(t, ds, "metadata")
		labels := nested(t, meta, "labels")
		for k, v := range wantLabels {
			if labels[k] != v {
				t.Errorf("node label %q: got %v, want %v", k, labels[k], v)
			}
		}
	})

	// Sidecar resource tests. expectedCPU is looked up from infra.yaml so
	// values stay in one place.
	sidecarTests := []struct {
		name      string
		resKind   string
		resName   string
		container string
		valuesKey string // key under sidecars in infra.yaml
	}{
		{"provisionerResources", "Deployment", "ebs-csi-controller", "csi-provisioner", "provisioner"},
		{"attacherResources", "Deployment", "ebs-csi-controller", "csi-attacher", "attacher"},
		{"snapshotterResources", "Deployment", "ebs-csi-controller", "csi-snapshotter", "snapshotter"},
		{"resizerResources", "Deployment", "ebs-csi-controller", "csi-resizer", "resizer"},
		{"nodeDriverRegistrarResources", "DaemonSet", "ebs-csi-node", "node-driver-registrar", "nodeDriverRegistrar"},
		{"livenessProbeResources", "DaemonSet", "ebs-csi-node", "liveness-probe", "livenessProbe"},
	}
	for _, tc := range sidecarTests {
		t.Run(tc.name, func(t *testing.T) {
			wantCPU, _ := nestedString(want, "sidecars", tc.valuesKey, "resources", "requests", "cpu")
			r := mustFind(t, resources, tc.resKind, tc.resName)
			ps := podSpec(t, r)
			c := findContainer(t, ps, tc.container)
			res := nested(t, c, "resources")
			cpu, _ := nestedString(res, "requests", "cpu")
			if cpu != wantCPU {
				t.Errorf("%s cpu request: got %s, want %s", tc.container, cpu, wantCPU)
			}
		})
	}

	t.Run("provisionerAdditionalArgs", func(t *testing.T) {
		wantArgs := nestedSlice(t, want, "sidecars", "provisioner", "additionalArgs")
		provisioner := findContainer(t, cPS, "csi-provisioner")
		for _, a := range wantArgs {
			if !hasArg(provisioner, mustString(t, a)) {
				t.Errorf("provisioner should have arg %q", a)
			}
		}
	})
}

func TestDebug(t *testing.T) {
	resources := renderChart(t, "debug")
	controller := mustFind(t, resources, "Deployment", "ebs-csi-controller")
	cPS := podSpec(t, controller)
	ebsPlugin := findContainer(t, cPS, "ebs-plugin")

	t.Run("debugLogs", func(t *testing.T) {
		if !hasArgAny(ebsPlugin, "-v=7", "--v=7") {
			t.Error("controller ebs-plugin should have -v=7 when debugLogs=true")
		}
	})

	t.Run("sdkDebugLog", func(t *testing.T) {
		if !hasArg(ebsPlugin, "--aws-sdk-debug-log=true") {
			t.Error("controller should have --aws-sdk-debug-log=true")
		}
	})
}

func TestMiscellaneous(t *testing.T) {
	resources := renderChart(t, "miscellaneous")
	want := loadValuesMap(t, "miscellaneous")
	controller := mustFind(t, resources, "Deployment", "ebs-csi-controller")
	cPS := podSpec(t, controller)

	ds := mustFind(t, resources, "DaemonSet", "ebs-csi-node")
	nPS := podSpec(t, ds)
	nodePlugin := findContainer(t, nPS, "ebs-plugin")

	t.Run("volumeModification", func(t *testing.T) {
		c := findContainer(t, cPS, "volumemodifier")
		if !hasArg(c, "--acknowledge-deprecation") {
			t.Error("volumemodifier should have --acknowledge-deprecation")
		}
	})

	t.Run("volumemodifierLogLevel", func(t *testing.T) {
		c := findContainer(t, cPS, "volumemodifier")
		if !hasArgAny(c, "-v=5", "--v=5") {
			t.Error("volumemodifier should have -v=5")
		}
	})

	t.Run("volumemodifierLeaderElection", func(t *testing.T) {
		c := findContainer(t, cPS, "volumemodifier")
		if !hasArg(c, "--leader-election=false") {
			t.Error("volumemodifier should have --leader-election=false")
		}
	})

	t.Run("volumemodifierVolumeMounts", func(t *testing.T) {
		wantMounts := nestedSlice(t, want, "sidecars", "volumemodifier", "volumeMounts")
		c := findContainer(t, cPS, "volumemodifier")
		mounts := nestedSlice(t, c, "volumeMounts")
		for _, wm := range wantMounts {
			wmObj := mustObj(t, wm)
			var found bool
			for _, m := range mounts {
				mm := mustObj(t, m)
				if mm["name"] == wmObj["name"] && mm["mountPath"] == wmObj["mountPath"] {
					found = true
				}
			}
			if !found {
				t.Errorf("volumemodifier should have mount %v at %v", wmObj["name"], wmObj["mountPath"])
			}
		}
	})

	t.Run("volumeAttachLimit", func(t *testing.T) {
		if !hasArg(nodePlugin, "--volume-attach-limit=25") {
			t.Error("node should have --volume-attach-limit=25")
		}
	})

	t.Run("fstrimInterval", func(t *testing.T) {
		if !hasArg(nodePlugin, "--fstrim-interval=0s") {
			t.Error("node should have --fstrim-interval=0s")
		}
	})

	t.Run("metadataLabeler", func(t *testing.T) {
		if !hasContainer(cPS, "metadata-labeler") {
			t.Error("controller should have metadata-labeler sidecar")
		}
	})

	t.Run("metadataLabelerLogLevel", func(t *testing.T) {
		c := findContainer(t, cPS, "metadata-labeler")
		if !hasArgAny(c, "-v=5", "--v=5") {
			t.Error("metadata-labeler should have -v=5")
		}
	})

	t.Run("additionalDaemonSets", func(t *testing.T) {
		extraDS := mustFind(t, resources, "DaemonSet", "ebs-csi-node-extra")
		extraPS := podSpec(t, extraDS)
		c := findContainer(t, extraPS, "ebs-plugin")
		if !hasArg(c, "--volume-attach-limit=15") {
			t.Error("additional DaemonSet should have --volume-attach-limit=15")
		}
	})
}

func TestNodeComponentOnly(t *testing.T) {
	resources := renderChart(t, "node-component-only")

	t.Run("noController", func(t *testing.T) {
		_, found := find(resources, "Deployment", "ebs-csi-controller")
		if found {
			t.Error("controller Deployment should not exist when nodeComponentOnly=true")
		}
	})

	t.Run("nodeExists", func(t *testing.T) {
		mustFind(t, resources, "DaemonSet", "ebs-csi-node")
	})
}

func TestSnapshotterRBAC(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "disabledByDefault"},
		{name: "v1beta1", args: []string{"--api-versions", "snapshot.storage.k8s.io/v1beta1"}, want: true},
		{name: "v1", args: []string{"--api-versions", "snapshot.storage.k8s.io/v1"}, want: true},
		{name: "forceEnable", args: []string{"--set", "sidecars.snapshotter.forceEnable=true"}, want: true},
		{name: "nodeOnly", args: []string{"--set", "nodeComponentOnly=true"}},
		{name: "nodeOnlyWithCRDs", args: []string{"--set", "nodeComponentOnly=true", "--api-versions", "snapshot.storage.k8s.io/v1"}},
		{name: "nodeOnlyForceEnable", args: []string{"--set", "nodeComponentOnly=true,sidecars.snapshotter.forceEnable=true"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"template", releaseName, chartPath()}, tc.args...)
			output, err := exec.CommandContext(t.Context(), helmBin(), args...).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template failed: %v\n%s", err, output)
			}
			resources := parseYAMLDocs(t, output)
			controller, found := find(resources, "Deployment", "ebs-csi-controller")
			if got := found && hasContainer(podSpec(t, controller), "csi-snapshotter"); got != tc.want {
				t.Errorf("snapshotter rendered: %v, want %v", got, tc.want)
			}
			for kind, name := range map[string]string{
				"ClusterRole":        "ebs-external-snapshotter-role",
				"ClusterRoleBinding": "ebs-csi-snapshotter-binding",
			} {
				if _, got := find(resources, kind, name); got != tc.want {
					t.Errorf("%s/%s rendered: %v, want %v", kind, name, got, tc.want)
				}
			}
		})
	}
}

func TestVolumeModifierDeprecation(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError string
	}{
		{name: "schema", wantError: "/controller/volumeModificationFeature/acknowledgeDeprecation"},
		{name: "template", args: []string{"--skip-schema-validation"}, wantError: "controller.volumeModificationFeature.acknowledgeDeprecation=true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", releaseName, chartPath(), "--set", "controller.volumeModificationFeature.enabled=true"}
			output, err := exec.CommandContext(t.Context(), helmBin(), append(args, tc.args...)...).CombinedOutput()
			if err == nil || !strings.Contains(string(output), tc.wantError) {
				t.Fatalf("helm template error = %v\n%s\nwant error containing %q", err, output, tc.wantError)
			}
		})
	}
}

func TestControllerSkipContainers(t *testing.T) {
	resources := renderChartWithSet(t,
		"sidecars.snapshotter.forceEnable=true",
		"controller.volumeModificationFeature.enabled=true",
		"controller.volumeModificationFeature.acknowledgeDeprecation=true",
		"sidecars.healthMonitor.enabled=true",
		"sidecars.metadataLabeler.enabled=true",
	)
	controller := mustFind(t, resources, "Deployment", "ebs-csi-controller")
	ps := podSpec(t, controller)
	// Ensure every optional container actually rendered.
	for _, name := range []string{"csi-snapshotter", "volumemodifier", "csi-external-health-monitor-controller", "metadata-labeler"} {
		findContainer(t, ps, name)
	}

	const annotation = "eks.amazonaws.com/skip-containers"
	value, ok := nestedString(controller, "spec", "template", "metadata", "annotations", annotation)
	if !ok {
		t.Fatalf("controller pod annotation %q must be a string", annotation)
	}
	skipContainers := strings.Split(value, ",")
	for _, container := range nestedSlice(t, ps, "containers") {
		name := mustString(t, mustObj(t, container)["name"])
		wantSkipped := name != "ebs-plugin" && name != "metadata-labeler"
		if skipped := slices.Contains(skipContainers, name); skipped != wantSkipped {
			t.Errorf("container %q listed in %s: got %t, want %t", name, annotation, skipped, wantSkipped)
		}
	}
}

// TestUseOldCSIDriver verifies that setting useOldCSIDriver=true omits
// fsGroupPolicy from the rendered CSIDriver object.
func TestUseOldCSIDriver(t *testing.T) {
	resources := renderChartWithSet(t, "useOldCSIDriver=true")
	csiDriver := mustFind(t, resources, "CSIDriver", "ebs.csi.aws.com")

	t.Run("fsGroupPolicyAbsent", func(t *testing.T) {
		spec := nested(t, csiDriver, "spec")
		if _, ok := spec["fsGroupPolicy"]; ok {
			t.Error("CSIDriver spec should not have fsGroupPolicy when useOldCSIDriver=true")
		}
	})
}

func TestPreventPodSchedulingIfMissing(t *testing.T) {
	tests := []struct {
		name        string
		kubeVersion string
		value       string
		wantPresent bool
		want        bool
	}{
		{name: "unsupported", kubeVersion: "1.35.10"},
		{name: "alphaDefault", kubeVersion: "1.36.10"},
		{name: "betaDefault", kubeVersion: "1.37.0", wantPresent: true, want: true},
		{name: "laterDefault", kubeVersion: "1.38.0", wantPresent: true, want: true},
		{name: "enabledOverride", kubeVersion: "1.36.10", value: "preventPodSchedulingIfMissing=true", wantPresent: true, want: true},
		{name: "disabledOverride", kubeVersion: "1.37.0", value: "preventPodSchedulingIfMissing=false", wantPresent: true},
		{name: "unsupportedEnabledOverride", kubeVersion: "1.35.10", value: "preventPodSchedulingIfMissing=true", wantPresent: true, want: true},
		{name: "unsupportedDisabledOverride", kubeVersion: "1.35.10", value: "preventPodSchedulingIfMissing=false", wantPresent: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sets []string
			if test.value != "" {
				sets = append(sets, test.value)
			}
			resources := renderChartWithKubeVersion(t, test.kubeVersion, sets...)
			csiDriver := mustFind(t, resources, "CSIDriver", "ebs.csi.aws.com")
			spec := nested(t, csiDriver, "spec")
			got, ok := spec["preventPodSchedulingIfMissing"]

			if ok != test.wantPresent {
				t.Errorf("CSIDriver spec.preventPodSchedulingIfMissing presence: got %t, want %t", ok, test.wantPresent)
				return
			}
			if ok && got != test.want {
				t.Errorf("CSIDriver spec.preventPodSchedulingIfMissing: got %v, want %t", got, test.want)
			}
		})
	}
}

// TestSelinux verifies that setting node.selinux=true sets seLinuxMount on the
// CSIDriver and adds the SELinux host mounts to the node ebs-plugin container.
// Skips the live cluster by asserting on rendered templates, so no
// SELinux-enabled nodes are required.
func TestSelinux(t *testing.T) {
	resources := renderChartWithSet(t, "node.selinux=true")
	csiDriver := mustFind(t, resources, "CSIDriver", "ebs.csi.aws.com")
	ds := mustFind(t, resources, "DaemonSet", "ebs-csi-node")
	nodePlugin := findContainer(t, podSpec(t, ds), "ebs-plugin")

	t.Run("seLinuxMountSet", func(t *testing.T) {
		spec := nested(t, csiDriver, "spec")
		if spec["seLinuxMount"] != true {
			t.Errorf("CSIDriver spec.seLinuxMount: got %v, want true", spec["seLinuxMount"])
		}
	})

	for _, wantPath := range []string{"/sys/fs/selinux", "/etc/selinux/config"} {
		t.Run("nodeMount/"+wantPath, func(t *testing.T) {
			mounts := nestedSlice(t, nodePlugin, "volumeMounts")
			var found bool
			for _, m := range mounts {
				if mustObj(t, m)["mountPath"] == wantPath {
					found = true
				}
			}
			if !found {
				t.Errorf("node ebs-plugin should mount %s", wantPath)
			}
		})
	}
}

func TestAdditionalDaemonSetsFalsyOverrides(t *testing.T) {
	resources := renderChartWithSet(t,
		"node.selinux=true",
		"additionalDaemonSets.extra.selinux=false",
		"additionalDaemonSets.extra.logLevel=0",
		"additionalDaemonSets.extra.enableWindows=false",
	)
	csiDriver := mustFind(t, resources, "CSIDriver", "ebs.csi.aws.com")
	defaultDS := mustFind(t, resources, "DaemonSet", "ebs-csi-node")
	extraDS := mustFind(t, resources, "DaemonSet", "ebs-csi-node-extra")

	hasSelinuxVolume := func(ds obj) bool {
		for _, v := range nestedSlice(t, podSpec(t, ds), "volumes") {
			if mustObj(t, v)["name"] == "selinux-sysfs" {
				return true
			}
		}
		return false
	}

	t.Run("seLinuxMountSet", func(t *testing.T) {
		spec := nested(t, csiDriver, "spec")
		if spec["seLinuxMount"] != true {
			t.Errorf("CSIDriver spec.seLinuxMount: got %v, want true", spec["seLinuxMount"])
		}
	})

	t.Run("defaultSelinuxVolume", func(t *testing.T) {
		if !hasSelinuxVolume(defaultDS) {
			t.Error("default DaemonSet should have the selinux-sysfs volume")
		}
	})

	t.Run("extraSelinuxFalse", func(t *testing.T) {
		if hasSelinuxVolume(extraDS) {
			t.Error("additional DaemonSet with selinux=false should not have the selinux-sysfs volume")
		}
	})

	t.Run("extraLogLevelZero", func(t *testing.T) {
		c := findContainer(t, podSpec(t, extraDS), "ebs-plugin")
		if !hasArg(c, "--v=0") {
			t.Errorf("additional DaemonSet with logLevel=0 should have --v=0, got args %v", containerArgs(c))
		}
	})

	t.Run("extraEnableWindowsFalse", func(t *testing.T) {
		_, found := find(resources, "DaemonSet", "ebs-csi-node-extra-windows")
		if found {
			t.Error("additional DaemonSet with enableWindows=false should not render a Windows DaemonSet")
		}
	})
}

// TestHealthMonitor verifies that the csi-external-health-monitor-controller sidecar, its RBAC and its metrics
// Service only render when sidecars.healthMonitor.enabled=true.
func TestHealthMonitor(t *testing.T) {
	const container = "csi-external-health-monitor-controller"

	t.Run("disabledByDefault", func(t *testing.T) {
		resources := renderChartWithSet(t, "controller.enableMetrics=true")
		if hasContainer(podSpec(t, mustFind(t, resources, "Deployment", "ebs-csi-controller")), container) {
			t.Errorf("controller should not have %s by default", container)
		}
		for kind, name := range map[string]string{
			"ClusterRole":        "ebs-external-health-monitor-role",
			"ClusterRoleBinding": "ebs-csi-health-monitor-binding",
			"Service":            "ebs-csi-controller-health-monitor",
		} {
			_, found := find(resources, kind, name)
			if found {
				t.Errorf("%s/%s should not render by default", kind, name)
			}
		}
	})

	resources := renderChartWithSet(t, "sidecars.healthMonitor.enabled=true", "controller.enableMetrics=true")

	t.Run("sidecar", func(t *testing.T) {
		c := findContainer(t, podSpec(t, mustFind(t, resources, "Deployment", "ebs-csi-controller")), container)
		for _, arg := range []string{"--csi-address=$(ADDRESS)", "--v=2", "--leader-election=true", "--http-endpoint=0.0.0.0:3308"} {
			if !hasArg(c, arg) {
				t.Errorf("%s should have %s, got args %v", container, arg, containerArgs(c))
			}
		}
		hasAddress := slices.ContainsFunc(nestedSlice(t, c, "env"), func(e any) bool {
			em, ok := e.(obj)
			return ok && em["name"] == "ADDRESS" && em["value"] == "/var/lib/csi/sockets/pluginproxy/csi.sock"
		})
		if !hasAddress {
			t.Errorf("%s should have the ADDRESS env var", container)
		}
		mountsSocket := slices.ContainsFunc(nestedSlice(t, c, "volumeMounts"), func(m any) bool {
			mm, ok := m.(obj)
			return ok && mm["name"] == "socket-dir" && mm["mountPath"] == "/var/lib/csi/sockets/pluginproxy/"
		})
		if !mountsSocket {
			t.Errorf("%s should mount socket-dir", container)
		}
	})

	t.Run("rbac", func(t *testing.T) {
		// The rules are regenerated from the sidecar's rbac.yaml, so only check the one it needs to write PVC health.
		cr := mustFind(t, resources, "ClusterRole", "ebs-external-health-monitor-role")
		canPatchStatus := false
		for _, rule := range nestedSlice(t, cr, "rules") {
			rm := mustObj(t, rule)
			if slices.Contains(nestedSlice(t, rm, "resources"), any("persistentvolumeclaims/status")) && slices.Contains(nestedSlice(t, rm, "verbs"), any("patch")) {
				canPatchStatus = true
			}
		}
		if !canPatchStatus {
			t.Error("ClusterRole should allow patching persistentvolumeclaims/status")
		}

		crb := mustFind(t, resources, "ClusterRoleBinding", "ebs-csi-health-monitor-binding")
		roleName, _ := nestedString(crb, "roleRef", "name")
		if roleName != "ebs-external-health-monitor-role" {
			t.Errorf("ClusterRoleBinding roleRef: got %q, want ebs-external-health-monitor-role", roleName)
		}
		subject := mustObj(t, nestedSlice(t, crb, "subjects")[0])
		if subject["name"] != "ebs-csi-controller-sa" {
			t.Errorf("ClusterRoleBinding subject: got %v, want ebs-csi-controller-sa", subject["name"])
		}
	})

	t.Run("metrics", func(t *testing.T) {
		svc := mustFind(t, resources, "Service", "ebs-csi-controller-health-monitor")
		assertServiceHasPort(t, svc, "metrics", 3308)
	})

	t.Run("nonDefaults", func(t *testing.T) {
		resources := renderChartWithSet(t, "sidecars.healthMonitor.enabled=true", "sidecars.healthMonitor.leaderElection.enabled=false",
			"sidecars.healthMonitor.logLevel=5", "sidecars.healthMonitor.additionalArgs={--list-volumes-interval=10m}")
		c := findContainer(t, podSpec(t, mustFind(t, resources, "Deployment", "ebs-csi-controller")), container)
		for _, arg := range []string{"--leader-election=false", "--v=5", "--list-volumes-interval=10m"} {
			if !hasArg(c, arg) {
				t.Errorf("%s should have %s, got args %v", container, arg, containerArgs(c))
			}
		}
		if hasArg(c, "--http-endpoint=0.0.0.0:3308") {
			t.Errorf("%s should not serve metrics without controller.enableMetrics, got args %v", container, containerArgs(c))
		}
	})
}

// TestLeaderElectionOverrides verifies that every controller sidecar with leaderElection values honors
// enabled=false and the lease tuning values documented in values.yaml.
func TestLeaderElectionOverrides(t *testing.T) {
	sidecars := []struct {
		valuesKey string
		container string
	}{
		{"provisioner", "csi-provisioner"},
		{"attacher", "csi-attacher"},
		{"resizer", "csi-resizer"},
		{"volumemodifier", "volumemodifier"},
	}
	leaseArgs := []string{
		"--leader-election-lease-duration=30s",
		"--leader-election-renew-deadline=20s",
		"--leader-election-retry-period=10s",
	}

	render := func(t *testing.T, enabled bool) obj {
		t.Helper()
		sets := []string{
			"controller.volumeModificationFeature.enabled=true",
			"controller.volumeModificationFeature.acknowledgeDeprecation=true",
		}
		for _, s := range sidecars {
			prefix := "sidecars." + s.valuesKey + ".leaderElection."
			sets = append(sets,
				fmt.Sprintf("%senabled=%t", prefix, enabled),
				prefix+"leaseDuration=30s",
				prefix+"renewDeadline=20s",
				prefix+"retryPeriod=10s",
			)
		}
		resources := renderChartWithSet(t, sets...)
		return podSpec(t, mustFind(t, resources, "Deployment", "ebs-csi-controller"))
	}

	t.Run("enabledWithLeaseTuning", func(t *testing.T) {
		ps := render(t, true)
		for _, s := range sidecars {
			c := findContainer(t, ps, s.container)
			for _, arg := range append([]string{"--leader-election=true"}, leaseArgs...) {
				if !hasArg(c, arg) {
					t.Errorf("%s should have %s, got args %v", s.container, arg, containerArgs(c))
				}
			}
		}
	})

	t.Run("disabled", func(t *testing.T) {
		ps := render(t, false)
		for _, s := range sidecars {
			c := findContainer(t, ps, s.container)
			if !hasArg(c, "--leader-election=false") {
				t.Errorf("%s should have --leader-election=false, got args %v", s.container, containerArgs(c))
			}
			for _, arg := range leaseArgs {
				if hasArg(c, arg) {
					t.Errorf("%s should not have %s when leader election is disabled, got args %v", s.container, arg, containerArgs(c))
				}
			}
		}
	})
}
