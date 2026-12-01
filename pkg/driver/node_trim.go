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
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// trimRun is an fstrim run in progress.
type trimRun struct {
	target string
	cancel context.CancelFunc
	done   chan struct{}
}

// trimFilesystemsPeriodically trims the filesystems of the staged volumes once per --fstrim-interval.
func (d *NodeService) trimFilesystemsPeriodically() {
	if d.options.CsiMountPointPath == "" {
		klog.InfoS("Not trimming filesystems, because --csi-mount-point-prefix is not set")
		return
	}
	interval := d.options.FstrimInterval
	// The random delay spreads the nodes of a cluster across the interval.
	//nolint:gosec // The delay doesn't need to be unpredictable.
	delay := rand.N(interval)
	klog.InfoS("Trimming filesystems periodically", "interval", interval, "firstTrim", time.Now().Add(delay).UTC().Format(time.RFC3339))
	time.Sleep(delay)
	for {
		d.trimFilesystems()
		time.Sleep(interval)
	}
}

// trimFilesystems runs fstrim on each writable filesystem mounted under the CSI mount point prefix.
// Like fstrim --listed-in, it skips read-only filesystems, and fstrim skips devices that don't support TRIM.
func (d *NodeService) trimFilesystems() {
	mountPoints, err := d.mounter.List()
	if err != nil {
		klog.ErrorS(err, "Could not list filesystems to trim")
		return
	}
	prefix := filepath.Clean(d.options.CsiMountPointPath) + "/"
	for _, mp := range mountPoints {
		if !strings.HasPrefix(mp.Path, prefix) || slices.Contains(mp.Opts, "ro") {
			continue
		}
		d.trimFilesystem(mp.Path)
	}
}

// trimFilesystem runs fstrim on the filesystem mounted at target until fstrim finishes or stopTrim stops it.
func (d *NodeService) trimFilesystem(target string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t := &trimRun{target: target, cancel: cancel, done: make(chan struct{})}
	defer close(t.done)
	d.trimMu.Lock()
	if d.unstaging[target] {
		d.trimMu.Unlock()
		return
	}
	d.trim = t
	d.trimMu.Unlock()
	defer func() {
		d.trimMu.Lock()
		d.trim = nil
		d.trimMu.Unlock()
	}()

	// Like fstrim --listed-in, skip a filesystem that is no longer mounted, because fstrim would trim the filesystem
	// that holds its mount point instead.
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	if err != nil || notMnt {
		return
	}
	start := time.Now()
	trimmed, err := d.mounter.Trim(ctx, target)
	switch {
	case ctx.Err() != nil:
		klog.InfoS("Stopped trimming filesystem to unstage it", "target", target, "duration", time.Since(start))
	case err != nil:
		klog.ErrorS(err, "Could not trim filesystem", "target", target)
	case trimmed == "":
		klog.V(4).InfoS("Not trimming filesystem because its device does not support TRIM", "target", target)
	default:
		klog.InfoS("Trimmed filesystem", "target", target, "duration", time.Since(start), "result", trimmed)
	}
}

// stopTrim keeps fstrim from running on the filesystem mounted at target until the returned function is called. If
// fstrim already runs there, stopTrim stops it and waits until it exits or ctx ends.
func (d *NodeService) stopTrim(ctx context.Context, target string) func() {
	d.trimMu.Lock()
	if d.unstaging == nil {
		d.unstaging = map[string]bool{}
	}
	d.unstaging[target] = true
	t := d.trim
	d.trimMu.Unlock()
	if t != nil && t.target == target {
		t.cancel()
		select {
		case <-t.done:
		case <-ctx.Done():
			klog.ErrorS(ctx.Err(), "fstrim didn't exit after it was stopped", "target", target)
		}
	}
	return func() {
		d.trimMu.Lock()
		delete(d.unstaging, target)
		d.trimMu.Unlock()
	}
}
