//go:build linux

/*
Copyright 2026 The Kubernetes Authors.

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

package driver

import (
	"context"
	"errors"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/driver/internal"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/mounter"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/testutil"
	mountutils "k8s.io/mount-utils"
)

const testMountPointPrefix = "/var/lib/kubelet/plugins/kubernetes.io/csi/ebs.csi.aws.com/"

func stagingPath(name string) string {
	return testMountPointPrefix + name + "/globalmount"
}

func trimTarget(d *NodeService) string {
	d.trimMu.Lock()
	defer d.trimMu.Unlock()
	if d.trim == nil {
		return ""
	}
	return d.trim.target
}

func TestTrimFilesystems(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := mounter.NewMockMounter(ctrl)

	d := &NodeService{mounter: m, options: &Options{CsiMountPointPath: "/var/lib/kubelet//plugins/kubernetes.io/csi/ebs.csi.aws.com"}}

	m.EXPECT().List().Return([]mountutils.MountPoint{
		{Device: "/dev/nvme1n1", Path: stagingPath("trimmed"), Type: "ext4", Opts: []string{"rw", "relatime"}},
		{Device: "/dev/nvme1n1", Path: "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pv/mount", Type: "ext4", Opts: []string{"rw"}},
		{Device: "/dev/nvme6n1", Path: "/var/lib/kubelet/plugins/kubernetes.io/csi/ebs.csi.aws.com-other/x/globalmount", Type: "ext4", Opts: []string{"rw"}},
		{Device: "/dev/nvme2n1", Path: stagingPath("read-only"), Type: "xfs", Opts: []string{"ro", "relatime"}},
		{Device: "/dev/nvme3n1", Path: stagingPath("unstaged"), Type: "ext4", Opts: []string{"rw"}},
		{Device: "/dev/nvme4n1", Path: stagingPath("not-supported"), Type: "xfs", Opts: []string{"rw"}},
		{Device: "/dev/nvme5n1", Path: stagingPath("failed"), Type: "ext4", Opts: []string{"rw"}},
	}, nil)
	fakeTrim := func(trimmed string, err error) func(context.Context, string) (string, error) {
		return func(_ context.Context, target string) (string, error) {
			if got := trimTarget(d); got != target {
				t.Errorf("trimming %q while stopTrim would stop %q", target, got)
			}
			return trimmed, err
		}
	}
	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(stagingPath("trimmed"))).Return(false, nil)
	m.EXPECT().Trim(testutil.AnyContext(), gomock.Eq(stagingPath("trimmed"))).DoAndReturn(fakeTrim("1 GiB (1073741824 bytes) trimmed", nil))
	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(stagingPath("unstaged"))).Return(true, nil)
	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(stagingPath("not-supported"))).Return(false, nil)
	m.EXPECT().Trim(testutil.AnyContext(), gomock.Eq(stagingPath("not-supported"))).DoAndReturn(fakeTrim("", nil))
	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(stagingPath("failed"))).Return(false, nil)
	m.EXPECT().Trim(testutil.AnyContext(), gomock.Eq(stagingPath("failed"))).DoAndReturn(fakeTrim("", errors.New("fstrim failed")))

	d.trimFilesystems()
	if got := trimTarget(d); got != "" {
		t.Errorf("trimFilesystems() left %q registered as being trimmed", got)
	}
}

func TestTrimFilesystemsListError(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := mounter.NewMockMounter(ctrl)
	m.EXPECT().List().Return(nil, errors.New("could not read /proc/mounts"))

	d := &NodeService{mounter: m, options: &Options{CsiMountPointPath: testMountPointPrefix}}
	d.trimFilesystems()
}

func startTrim(t *testing.T, d *NodeService, m *mounter.MockMounter, target string, wait func(ctx context.Context)) (context.Context, chan struct{}) {
	t.Helper()
	started := make(chan context.Context)
	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(target)).Return(false, nil)
	m.EXPECT().Trim(testutil.AnyContext(), gomock.Eq(target)).DoAndReturn(func(ctx context.Context, _ string) (string, error) {
		started <- ctx
		wait(ctx)
		return "", ctx.Err()
	})
	finished := make(chan struct{})
	go func() {
		d.trimFilesystem(target)
		close(finished)
	}()
	return <-started, finished
}

func TestNodeUnstageVolumeStopsTrim(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := mounter.NewMockMounter(ctrl)
	d := &NodeService{mounter: m, inFlight: internal.NewInFlight(), options: &Options{CsiMountPointPath: testMountPointPrefix}}
	target := stagingPath("vol")
	_, finished := startTrim(t, d, m, target, func(ctx context.Context) { <-ctx.Done() })

	m.EXPECT().GetDeviceNameFromMount(gomock.Eq(target)).Return("/dev/nvme1n1", 1, nil)
	m.EXPECT().Unstage(gomock.Eq(target)).DoAndReturn(func(string) error {
		if got := trimTarget(d); got != "" {
			t.Errorf("unmounting while %q is being trimmed", got)
		}
		// A pass that reaches the filesystem during the unmount doesn't trim it.
		d.trimFilesystem(target)
		return nil
	})
	_, err := d.NodeUnstageVolume(t.Context(), &csi.NodeUnstageVolumeRequest{VolumeId: "vol-test", StagingTargetPath: target})
	if err != nil {
		t.Fatalf("NodeUnstageVolume() error = %v", err)
	}
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("NodeUnstageVolume() didn't stop the trim")
	}

	m.EXPECT().IsLikelyNotMountPoint(gomock.Eq(target)).Return(true, nil)
	d.trimFilesystem(target)
}

func TestStopTrim(t *testing.T) {
	ctrl := gomock.NewController(t)
	m := mounter.NewMockMounter(ctrl)
	d := &NodeService{mounter: m, options: &Options{CsiMountPointPath: testMountPointPrefix}}
	target := stagingPath("vol")
	// Like an fstrim stuck on a discard, this one ignores cancellation.
	release := make(chan struct{})
	trimCtx, finished := startTrim(t, d, m, target, func(context.Context) { <-release })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	d.stopTrim(ctx, stagingPath("other"))()
	if trimCtx.Err() != nil {
		t.Errorf("stopTrim() of another filesystem stopped the trim of %q", target)
	}

	allowTrim := d.stopTrim(ctx, target)
	if trimCtx.Err() == nil {
		t.Errorf("stopTrim() didn't stop the trim of %q", target)
	}
	if got := trimTarget(d); got != target {
		t.Errorf("trimFilesystem() returned before fstrim exited")
	}

	close(release)
	<-finished
	allowTrim()
	if got := trimTarget(d); got != "" {
		t.Errorf("trimFilesystem() left %q registered as being trimmed", got)
	}
}
