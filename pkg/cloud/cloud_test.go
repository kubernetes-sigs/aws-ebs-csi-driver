/*
Copyright 2019 The Kubernetes Authors.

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

package cloud

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	smtypes "github.com/aws/aws-sdk-go-v2/service/sagemaker/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/ptr"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/golang/mock/gomock"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/batcher"
	dm "github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/cloud/devicemanager"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/expiringcache"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/testutil"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	defaultZone     = "test-az"
	expZone         = "us-west-2b"
	expZoneID       = "use2-az2"
	defaultVolumeID = "vol-test-1234"
	defaultNodeID   = "node-1234"
	defaultPath     = "/dev/xvdaa"

	defaultCreateDiskDeadline = time.Second * 5

	testInitializationSleep = 200 * time.Microsecond
)

func init() {
	// Ensure variables are initialized
	// TODO: Figure out a cleaner way to do this in tests
	initVariables()
}

func generateVolumes(volIDCount, volTagCount int) []types.Volume {
	volumes := make([]types.Volume, 0, volIDCount+volTagCount)

	for i := range volIDCount {
		volumeID := fmt.Sprintf("vol-%d", i)
		volumes = append(volumes, types.Volume{VolumeId: aws.String(volumeID)})
	}

	for i := range volTagCount {
		volumeName := fmt.Sprintf("vol-name-%d", i)
		volumes = append(volumes, types.Volume{Tags: []types.Tag{{Key: aws.String(VolumeNameTagKey), Value: aws.String(volumeName)}}})
	}

	return volumes
}

func extractVolumeIdentifiers(volumes []types.Volume) (volumeIDs []string, volumeNames []string) {
	for _, volume := range volumes {
		if volume.VolumeId != nil {
			volumeIDs = append(volumeIDs, *volume.VolumeId)
		}
		for _, tag := range volume.Tags {
			if tag.Key != nil && *tag.Key == VolumeNameTagKey && tag.Value != nil {
				volumeNames = append(volumeNames, *tag.Value)
			}
		}
	}
	return volumeIDs, volumeNames
}

func TestNewCloud(t *testing.T) {
	testCases := []struct {
		name              string
		region            string
		awsSdkDebugLog    bool
		userAgentExtra    string
		batchingEnabled   bool
		deprecatedMetrics bool
	}{
		{
			name:            "success: with awsSdkDebugLog, userAgentExtra, and batchingEnabled",
			region:          "us-east-1",
			awsSdkDebugLog:  true,
			userAgentExtra:  "example_user_agent_extra",
			batchingEnabled: true,
		},
		{
			name:           "success: with only awsSdkDebugLog, and userAgentExtra",
			region:         "us-east-1",
			awsSdkDebugLog: true,
			userAgentExtra: "example_user_agent_extra",
		},
		{
			name:   "success: with only region",
			region: "us-east-1",
		},
	}
	for _, tc := range testCases {
		ec2Cloud := NewCloud(tc.region, tc.awsSdkDebugLog, tc.userAgentExtra, tc.batchingEnabled, tc.deprecatedMetrics)
		ec2CloudAscloud, ok := ec2Cloud.(*cloud)
		if !ok {
			t.Fatalf("could not assert object ec2Cloud as cloud type, %v", ec2Cloud)
		}
		assert.Equal(t, ec2CloudAscloud.region, tc.region)
		if tc.batchingEnabled {
			assert.NotNil(t, ec2CloudAscloud.bm)
		} else {
			assert.Nil(t, ec2CloudAscloud.bm)
		}
	}
}
func TestBatchDescribeVolumes(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		volumes  []types.Volume
		expErr   error
		mockFunc func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume)
	}{
		{
			name:    "success: volume by ID",
			volumes: generateVolumes(10, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				volumeOutput := &ec2.DescribeVolumesOutput{Volumes: volumes}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(volumeOutput, expErr).Times(1)
			},
			expErr: nil,
		},
		{
			name:    "success: volume by tag",
			volumes: generateVolumes(0, 10),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				volumeOutput := &ec2.DescribeVolumesOutput{Volumes: volumes}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(volumeOutput, expErr).Times(1)
			},
			expErr: nil,
		},
		{
			name:    "success: volume by ID and tag",
			volumes: generateVolumes(10, 10),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				volumeOutput := &ec2.DescribeVolumesOutput{Volumes: volumes}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(volumeOutput, expErr).Times(2)
			},
			expErr: nil,
		},
		{
			name:    "success: max capacity",
			volumes: generateVolumes(500, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				volumeOutput := &ec2.DescribeVolumesOutput{Volumes: volumes}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(volumeOutput, expErr).Times(1)
			},
			expErr: nil,
		},
		{
			name:    "success: capacity exceeded",
			volumes: generateVolumes(550, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				volumeOutput := &ec2.DescribeVolumesOutput{Volumes: volumes}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(volumeOutput, expErr).Times(2)
			},
			expErr: nil,
		},
		{
			name:    "fail: EC2 API generic error",
			volumes: generateVolumes(4, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(nil, expErr).Times(1)
			},
			expErr: errors.New("Generic EC2 API error"),
		},
		{
			name:    "fail: volume not found",
			volumes: generateVolumes(1, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(nil, expErr).Times(1)
			},
			expErr: errors.New("volume not found"),
		},
		{
			name: "fail: invalid tag",
			volumes: []types.Volume{
				{
					Tags: []types.Tag{
						{Key: aws.String("InvalidKey"), Value: aws.String("InvalidValue")},
					},
				},
			},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
			},
			expErr: errors.New("invalid tag"),
		},
		{
			name:    "fail: invalid request",
			volumes: []types.Volume{{VolumeId: aws.String("")}},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumes []types.Volume) {
			},
			expErr: ErrInvalidRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)
			cloudInstance, ok := c.(*cloud)
			if !ok {
				t.Fatalf("could not assert cloudInstance as type cloud, %v", cloudInstance)
			}
			cloudInstance.bm = newBatcherManager(cloudInstance.ec2)

			tc.mockFunc(mockEC2, tc.expErr, tc.volumes)
			volumeIDs, volumeNames := extractVolumeIdentifiers(tc.volumes)
			executeDescribeVolumesTest(t, cloudInstance, volumeIDs, volumeNames, tc.expErr)
		})
	}
}
func executeDescribeVolumesTest(t *testing.T, c *cloud, volumeIDs, volumeNames []string, expErr error) {
	t.Helper()
	var wg sync.WaitGroup

	getRequestForID := func(id string) *ec2.DescribeVolumesInput {
		return &ec2.DescribeVolumesInput{VolumeIds: []string{id}}
	}

	getRequestForTag := func(volName string) *ec2.DescribeVolumesInput {
		return &ec2.DescribeVolumesInput{
			Filters: []types.Filter{
				{
					Name:   aws.String("tag:" + VolumeNameTagKey),
					Values: []string{volName},
				},
			},
		}
	}

	requests := make([]*ec2.DescribeVolumesInput, 0, len(volumeIDs)+len(volumeNames))
	for _, volumeID := range volumeIDs {
		requests = append(requests, getRequestForID(volumeID))
	}
	for _, volumeName := range volumeNames {
		requests = append(requests, getRequestForTag(volumeName))
	}

	r := make([]chan *types.Volume, len(requests))
	e := make([]chan error, len(requests))

	for i, request := range requests {
		wg.Add(1)
		r[i] = make(chan *types.Volume, 1)
		e[i] = make(chan error, 1)
		go func(resultCh chan *types.Volume, errCh chan error) {
			defer wg.Done()
			volume, err := c.batchDescribeVolumes(request)
			if err != nil {
				errCh <- err
				return
			}
			resultCh <- volume
		}(r[i], e[i])
	}

	wg.Wait()

	for i := range requests {
		select {
		case result := <-r[i]:
			if result == nil {
				t.Errorf("Received nil result for a request")
			}
		case err := <-e[i]:
			if expErr == nil {
				t.Errorf("Error while processing request: %v", err)
			}
			if !errors.Is(err, expErr) {
				t.Errorf("Expected error %v, but got %v", expErr, err)
			}
		default:
			t.Errorf("Did not receive a result or an error for a request")
		}
	}
}

func TestBatchDescribeInstances(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		instanceIDs []string
		mockFunc    func(mockEC2 *MockEC2API, expErr error, reservations []types.Reservation)
		expErr      error
	}{
		{
			name:        "success: instance by ID",
			instanceIDs: []string{"i-001", "i-002", "i-003"},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, reservations []types.Reservation) {
				reservationOutput := &ec2.DescribeInstancesOutput{Reservations: reservations}
				mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeInstancesInput{})).Return(reservationOutput, expErr).Times(1)
			},
			expErr: nil,
		},
		{
			name:        "fail: EC2 API generic error",
			instanceIDs: []string{"i-001", "i-002", "i-003"},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, reservations []types.Reservation) {
				mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeInstancesInput{})).Return(nil, expErr).Times(1)
			},
			expErr: errors.New("generic EC2 API error"),
		},
		{
			name:        "fail: invalid request",
			instanceIDs: []string{""},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, reservations []types.Reservation) {
			},
			expErr: ErrInvalidRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)
			cloudInstance, ok := c.(*cloud)
			if !ok {
				t.Fatalf("could not assert cloudInstance as type cloud, %v", cloudInstance)
			}
			cloudInstance.bm = newBatcherManager(cloudInstance.ec2)

			// Setup mocks
			var instances []types.Instance
			for _, instanceID := range tc.instanceIDs {
				instances = append(instances, types.Instance{InstanceId: aws.String(instanceID)})
			}
			reservation := types.Reservation{Instances: instances}
			reservations := []types.Reservation{reservation}
			tc.mockFunc(mockEC2, tc.expErr, reservations)

			executeDescribeInstancesTest(t, cloudInstance, tc.instanceIDs, tc.expErr)
		})
	}
}

func executeDescribeInstancesTest(t *testing.T, c *cloud, instanceIDs []string, expErr error) {
	t.Helper()
	var wg sync.WaitGroup

	getRequestForID := func(id string) *ec2.DescribeInstancesInput {
		return &ec2.DescribeInstancesInput{InstanceIds: []string{id}}
	}

	requests := make([]*ec2.DescribeInstancesInput, 0, len(instanceIDs))
	for _, instanceID := range instanceIDs {
		requests = append(requests, getRequestForID(instanceID))
	}

	r := make([]chan types.Instance, len(requests))
	e := make([]chan error, len(requests))

	for i, request := range requests {
		wg.Add(1)
		r[i] = make(chan types.Instance, 1)
		e[i] = make(chan error, 1)

		go func(resultCh chan types.Instance, errCh chan error) {
			defer wg.Done()
			instance, err := c.batchDescribeInstances(request)
			if err != nil {
				errCh <- err
				return
			}
			resultCh <- *instance
		}(r[i], e[i])
	}

	wg.Wait()

	for i := range requests {
		select {
		case result := <-r[i]:
			if &result == (&types.Instance{}) {
				t.Errorf("Received nil result for a request")
			}
		case err := <-e[i]:
			if expErr == nil {
				t.Errorf("Error while processing request: %v", err)
			}
			if !errors.Is(err, expErr) {
				t.Errorf("Expected error %v, but got %v", expErr, err)
			}
		default:
			t.Errorf("Did not receive a result or an error for a request")
		}
	}
}

func generateSnapshots(snapIDCount, snapTagCount int) []types.Snapshot {
	snapshots := make([]types.Snapshot, 0, snapIDCount+snapTagCount)

	for i := range snapIDCount {
		snapID := fmt.Sprintf("snap-%d", i)
		snapshots = append(snapshots, types.Snapshot{SnapshotId: aws.String(snapID)})
	}

	for i := range snapTagCount {
		snapshotName := fmt.Sprintf("snap-name-%d", i)
		snapshots = append(snapshots, types.Snapshot{Tags: []types.Tag{{Key: aws.String(SnapshotNameTagKey), Value: aws.String(snapshotName)}}})
	}

	return snapshots
}

func extractSnapshotIdentifiers(snapshots []types.Snapshot) (snapshotIDs []string, snapshotNames []string) {
	for _, snapshot := range snapshots {
		if snapshot.SnapshotId != nil {
			snapshotIDs = append(snapshotIDs, *snapshot.SnapshotId)
		}
		for _, tag := range snapshot.Tags {
			if tag.Key != nil && *tag.Key == SnapshotNameTagKey && tag.Value != nil {
				snapshotNames = append(snapshotNames, *tag.Value)
			}
		}
	}
	return snapshotIDs, snapshotNames
}

func TestBatchDescribeSnapshots(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name      string
		snapshots []types.Snapshot
		mockFunc  func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot)
		expErr    error
	}{
		{
			name:      "success: snapshot by ID",
			snapshots: generateSnapshots(3, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				snapshotOutput := &ec2.DescribeSnapshotsOutput{Snapshots: snapshots}
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(snapshotOutput, expErr).Times(1)
			},
		},
		{
			name:      "success: snapshot by tag",
			snapshots: generateSnapshots(0, 3),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				snapshotOutput := &ec2.DescribeSnapshotsOutput{Snapshots: snapshots}
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(snapshotOutput, expErr).Times(1)
			},
		},
		{
			name:      "success: snapshot by ID and tag",
			snapshots: generateSnapshots(3, 4),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				snapshotOutput := &ec2.DescribeSnapshotsOutput{Snapshots: snapshots}
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(snapshotOutput, expErr).Times(2)
			},
		},
		{
			name:      "fail: EC2 API generic error",
			snapshots: generateSnapshots(3, 2),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(nil, expErr).Times(2)
			},
			expErr: errors.New("generic EC2 API error"),
		},
		{
			name:      "fail: Snapshot not found by ID",
			snapshots: generateSnapshots(3, 0),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				snapshotOutput := &ec2.DescribeSnapshotsOutput{Snapshots: snapshots[1:]} // Leave out first snapshot
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(snapshotOutput, nil).Times(1)
			},
			expErr: ErrNotFound,
		},
		{
			name:      "fail: Snapshot not found by tag",
			snapshots: generateSnapshots(0, 2),
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
				snapshotOutput := &ec2.DescribeSnapshotsOutput{Snapshots: snapshots[1:]} // Leave out first snapshot
				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(snapshotOutput, nil).Times(1)
			},
			expErr: ErrNotFound,
		},
		{
			name:      "fail: invalid request",
			snapshots: []types.Snapshot{{SnapshotId: aws.String("")}},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, snapshots []types.Snapshot) {
			},
			expErr: ErrInvalidRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)
			cloudInstance, ok := c.(*cloud)
			if !ok {
				t.Fatalf("could not assert cloudInstance as type cloud, %v", cloudInstance)
			}
			cloudInstance.bm = newBatcherManager(cloudInstance.ec2)

			tc.mockFunc(mockEC2, tc.expErr, tc.snapshots)
			snapshotIDs, snapshotNames := extractSnapshotIdentifiers(tc.snapshots)
			executeDescribeSnapshotsTest(t, cloudInstance, snapshotIDs, snapshotNames, tc.expErr)
		})
	}
}

func executeDescribeSnapshotsTest(t *testing.T, c *cloud, snapshotIDs, snapshotNames []string, expErr error) {
	t.Helper()
	var wg sync.WaitGroup

	getRequestForID := func(id string) *ec2.DescribeSnapshotsInput {
		return &ec2.DescribeSnapshotsInput{SnapshotIds: []string{id}}
	}

	getRequestForTag := func(snapName string) *ec2.DescribeSnapshotsInput {
		return &ec2.DescribeSnapshotsInput{
			Filters: []types.Filter{
				{
					Name:   aws.String("tag:" + SnapshotNameTagKey),
					Values: []string{snapName},
				},
			},
		}
	}

	requests := make([]*ec2.DescribeSnapshotsInput, 0, len(snapshotIDs)+len(snapshotNames))
	for _, snapshotID := range snapshotIDs {
		requests = append(requests, getRequestForID(snapshotID))
	}
	for _, snapshotName := range snapshotNames {
		requests = append(requests, getRequestForTag(snapshotName))
	}

	r := make([]chan *types.Snapshot, len(requests))
	e := make([]chan error, len(requests))

	for i, request := range requests {
		wg.Add(1)
		r[i] = make(chan *types.Snapshot, 1)
		e[i] = make(chan error, 1)

		go func(resultCh chan *types.Snapshot, errCh chan error) {
			defer wg.Done()
			snapshot, err := c.batchDescribeSnapshots(request)
			if err != nil {
				errCh <- err
				return
			}
			resultCh <- snapshot
		}(r[i], e[i])
	}

	wg.Wait()

	for i := range requests {
		select {
		case result := <-r[i]:
			if result == nil {
				t.Errorf("Received nil for a request")
			}
		case err := <-e[i]:
			if expErr == nil {
				t.Errorf("Error while processing request: %v", err)
			}
			if !errors.Is(err, expErr) {
				t.Errorf("Expected error %v, but got %v", expErr, err)
			}
		default:
			t.Errorf("Did not receive a result or an error for a request")
		}
	}
}

func TestCheckDesiredState(t *testing.T) {
	testCases := []struct {
		name           string
		volumeID       string
		desiredSizeGiB int32
		options        *ModifyDiskOptions
		expErr         error
	}{
		{
			name:           "success: normal path",
			volumeID:       "vol-001",
			desiredSizeGiB: 5,
			options: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP2,
				IOPS:       3000,
				Throughput: 1000,
			},
		},
		{
			name:           "failure: volume is still being expanded",
			volumeID:       "vol-001",
			desiredSizeGiB: 500,
			options: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP2,
				IOPS:       3000,
				Throughput: 1000,
			},
			expErr: errors.New("volume \"vol-001\" is still being expanded to 500 size"),
		},
		{
			name:           "failure: volume is still being modified to iops",
			volumeID:       "vol-001",
			desiredSizeGiB: 50,
			options: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP2,
				IOPS:       4000,
				Throughput: 1000,
			},
			expErr: errors.New("volume \"vol-001\" is still being modified to iops 4000"),
		},
		{
			name:           "failure: volume is still being modifed to type",
			volumeID:       "vol-001",
			desiredSizeGiB: 50,
			options: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP3,
				IOPS:       3000,
				Throughput: 1000,
			},
			expErr: fmt.Errorf("volume \"vol-001\" is still being modified to type %q", VolumeTypeGP3),
		},
		{
			name:           "failure: volume is still being modified to throughput",
			volumeID:       "vol-001",
			desiredSizeGiB: 5,
			options: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP2,
				IOPS:       3000,
				Throughput: 2000,
			},
			expErr: errors.New("volume \"vol-001\" is still being modified to throughput 2000"),
		},
		{
			name:           "failure: volume is still being modified to TrimOnAttach",
			volumeID:       "vol-001",
			desiredSizeGiB: 5,
			options: &ModifyDiskOptions{
				VolumeType:   VolumeTypeGP2,
				TrimOnAttach: string(types.TrimOnAttachDisabled),
			},
			expErr: errors.New("volume \"vol-001\" is still being modified to TrimOnAttach \"disabled\""),
		},
	}
	for _, tc := range testCases {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		c := newCloud(mockEC2)
		cloudInstance, ok := c.(*cloud)
		if !ok {
			t.Fatalf("could not assert cloudInstance as type cloud, %v", cloudInstance)
		}
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{
				{
					VolumeId:   aws.String("vol-001"),
					Size:       aws.Int32(50),
					VolumeType: types.VolumeTypeGp2,
					Iops:       aws.Int32(3000),
					Throughput: aws.Int32(1000),
				},
			},
		}, nil)
		_, err := cloudInstance.checkDesiredState(t.Context(), tc.volumeID, tc.desiredSizeGiB, tc.options)
		if err != nil {
			if tc.expErr == nil {
				t.Fatalf("Did not expect to get an error but got %q", err)
			} else if tc.expErr.Error() != err.Error() {
				t.Fatalf("checkDesiredState() failed: expected error %q, got: %q", tc.expErr, err)
			}
		} else {
			if tc.expErr != nil {
				t.Fatalf("checkDesiredState() failed: expected error got nothing")
			}
		}
	}
}

func TestBatchDescribeVolumesModifications(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name      string
		volumeIDs []string
		mockFunc  func(mockEC2 *MockEC2API, expErr error, volumeModifications []types.VolumeModification)
		expErr    error
	}{
		{
			name:      "success: volumeModification by ID",
			volumeIDs: []string{"vol-001", "vol-002", "vol-003"},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumeModifications []types.VolumeModification) {
				volumeModificationsOutput := &ec2.DescribeVolumesModificationsOutput{VolumesModifications: volumeModifications}
				mockEC2.EXPECT().DescribeVolumesModifications(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesModificationsInput{})).Return(volumeModificationsOutput, expErr).Times(1)
			},
			expErr: nil,
		},
		{
			name:      "fail: EC2 API generic error",
			volumeIDs: []string{"vol-001", "vol-002", "vol-003"},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumeModifications []types.VolumeModification) {
				mockEC2.EXPECT().DescribeVolumesModifications(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesModificationsInput{})).Return(nil, expErr).Times(1)
			},
			expErr: errors.New("generic EC2 API error"),
		},
		{
			name:      "fail: invalid request",
			volumeIDs: []string{""},
			mockFunc: func(mockEC2 *MockEC2API, expErr error, volumeModifications []types.VolumeModification) {
			},
			expErr: ErrInvalidRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)
			cloudInstance, ok := c.(*cloud)
			if !ok {
				t.Fatalf("could not assert cloudInstance as type cloud, %v", cloudInstance)
			}
			cloudInstance.bm = newBatcherManager(cloudInstance.ec2)

			// Setup mocks
			var volumeModifications []types.VolumeModification
			for _, volumeID := range tc.volumeIDs {
				volumeModifications = append(volumeModifications, types.VolumeModification{VolumeId: aws.String(volumeID)})
			}
			tc.mockFunc(mockEC2, tc.expErr, volumeModifications)

			executeDescribeVolumesModificationsTest(t, cloudInstance, tc.volumeIDs, tc.expErr)
		})
	}
}

func executeDescribeVolumesModificationsTest(t *testing.T, c *cloud, volumeIDs []string, expErr error) {
	t.Helper()
	var wg sync.WaitGroup

	getRequestForID := func(id string) *ec2.DescribeVolumesModificationsInput {
		return &ec2.DescribeVolumesModificationsInput{VolumeIds: []string{id}}
	}

	requests := make([]*ec2.DescribeVolumesModificationsInput, 0, len(volumeIDs))
	for _, volumeID := range volumeIDs {
		requests = append(requests, getRequestForID(volumeID))
	}

	r := make([]chan types.VolumeModification, len(requests))
	e := make([]chan error, len(requests))

	for i, request := range requests {
		wg.Add(1)
		r[i] = make(chan types.VolumeModification, 1)
		e[i] = make(chan error, 1)

		go func(resultCh chan types.VolumeModification, errCh chan error) {
			defer wg.Done()
			volumeModification, err := c.batchDescribeVolumesModifications(request)
			if err != nil {
				errCh <- err
				return
			}
			resultCh <- *volumeModification
		}(r[i], e[i])
	}

	wg.Wait()

	for i := range requests {
		select {
		case result := <-r[i]:
			if &result == (&types.VolumeModification{}) {
				t.Errorf("Received nil result for a request")
			}
		case err := <-e[i]:
			if expErr == nil {
				t.Errorf("Error while processing request: %v", err)
			}
			if !errors.Is(err, expErr) {
				t.Errorf("Expected error %v, but got %v", expErr, err)
			}
		default:
			t.Errorf("Did not receive a result or an error for a request")
		}
	}
}

// dryRunMaxIOPSError mimics the EC2 error returned by the IOPS-limit DryRun CreateVolume call,
// reporting the fallback maximum for the requested volume type.
func dryRunMaxIOPSError(volumeType types.VolumeType) error {
	maxIops := gp3FallbackMaxIOPS
	switch string(volumeType) {
	case VolumeTypeIO1:
		maxIops = io1FallbackMaxIOPS
	case VolumeTypeIO2, VolumeTypeIO2A:
		maxIops = io2FallbackMaxIOPS
	}
	return fmt.Errorf("Volume iops of 2147483647 is too high; maximum is %d.", maxIops)
}

func TestCreateDisk(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                 string
		volumeName           string
		volState             string
		responseZone         string
		responseZoneID       string
		diskOptions          *DiskOptions
		expDisk              *Disk
		expErr               error
		expCreateVolumeErr   error
		expCopyVolumesErr    error
		expDescVolumeErr     error
		expCreateTagsErr     error
		expCreateVolumeInput *ec2.CreateVolumeInput
		expCopyVolumesInput  *ec2.CopyVolumesInput
	}{
		{
			name:       "success: normal",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: volume in-use state",
			volumeName: "vol-test-name",
			volState:   "in-use",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: normal clone",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: zone name request returns resolved zone ID",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
			},
			responseZoneID:       "usw2-az1",
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   defaultZone,
				AvailabilityZoneID: "usw2-az1",
			},
		},
		{
			name:       "success: clone returns resolved zone and zone ID",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:  util.GiBToBytes(1),
				Tags:           map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID: "test-vol-id",
			},
			responseZone:        "us-west-2b",
			responseZoneID:      "usw2-az2",
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   "us-west-2b",
				AvailabilityZoneID: "usw2-az2",
			},
		},
		{
			name:       "success: normal with iops",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(500),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				IOPS:          6000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      500,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(6000),
			},
			expErr: nil,
		},
		{
			name:       "success: clone with iops",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(500),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				IOPS:             6000,
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      500,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(6000),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with gp2 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				VolumeType:    VolumeTypeGP2,
				Tags:          map[string]string{VolumeNameTagKey: "vol-test"},
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: clone with gp2 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeGP2,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              nil,
		},
		{
			name:       "success: normal with io2 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2,
				IOPSPerGB:     100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone with io2 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeIO2,
				IOPSPerGB:        100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: io1 with IOPS parameter",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(200),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO1,
				IOPS:          100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      200,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone io1 with IOPS parameter",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(200),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeIO1,
				IOPSPerGB:        100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      200,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(10000),
			},
			expErr: nil,
		},
		{
			name:       "success: io2 with IOPS parameter",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2,
				IOPS:          100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone io2 with IOPS parameter",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeIO2,
				IOPSPerGB:        100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with gp3 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(400),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeGP3,
				IOPS:          3000,
				Throughput:    125,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      400,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops:       aws.Int32(3000),
				Throughput: aws.Int32(125),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with gp3a options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(1),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZoneID: expZoneID,
				VolumeType:         VolumeTypeGP3A,
				IOPS:               1000,
				Throughput:         125,
			},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   defaultZone,
				AvailabilityZoneID: expZoneID,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops:       aws.Int32(1000),
				Throughput: aws.Int32(125),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with io2a options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZoneID: expZoneID,
				VolumeType:         VolumeTypeIO2A,
				IOPS:               100,
			},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        4,
				AvailabilityZone:   defaultZone,
				AvailabilityZoneID: expZoneID,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with gp3a iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeGP3A,
				IOPSPerGB:     1000,
				Throughput:    125,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops:       aws.Int32(1000),
				Throughput: aws.Int32(125),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with io2a iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2A,
				IOPSPerGB:     25,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone gp3 options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(400),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeGP3,
				IOPS:             3000,
				Throughput:       125,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      400,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops:       aws.Int32(3000),
				Throughput: aws.Int32(125),
			},
			expErr: nil,
		},
		{
			name:       "success: clone gp3a options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeGP3A,
				IOPSPerGB:        1000,
				Throughput:       125,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops:       aws.Int32(1000),
				Throughput: aws.Int32(125),
			},
			expErr: nil,
		},
		{
			name:       "success: clone io2a options",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(4),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SourceVolumeID:   "test-vol-id",
				AvailabilityZone: defaultZone,
				VolumeType:       VolumeTypeIO2A,
				IOPSPerGB:        25,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: normal with provided zone",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: normal with provided zone-id",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(1),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZoneID: expZoneID,
			},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   defaultZone,
				AvailabilityZoneID: expZoneID,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: normal with encrypted volume",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				Encrypted:        aws.Bool(true),
				KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: clone with encrypted volume",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				Encrypted:        aws.Bool(true),
				KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              nil,
		},
		{
			name:       "success: outpost volume",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: outpost clone",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              nil,
		},
		{
			name:       "success: empty outpost arn",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
				OutpostArn:       "",
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: empty outpost arn clone",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
				OutpostArn:       "",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              nil,
		},
		{
			name:       "fail: ec2.CreateVolume returned CreateVolume error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               errors.New("could not create volume in EC2: CreateVolume generic error"),
			expCreateVolumeErr:   errors.New("CreateVolume generic error"),
		},
		{
			name:       "fail: ec2.CopyVolume returned CopyVolume error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SourceVolumeID:   "test-vol-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              errors.New("could not create volume in EC2: CopyVolumes generic error"),
			expCopyVolumesErr:   errors.New("CopyVolumes generic error"),
		},
		{
			name:       "fail: ec2.CreateVolume returned snapshot not found error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               ErrSourceNotFound,
			expCreateVolumeErr: &smithy.GenericAPIError{
				Code:    "InvalidSnapshot.NotFound",
				Message: "Snapshot not found",
			},
		},
		{
			name:       "fail: ec2.CopyVolumes returned source volume not found error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SourceVolumeID:   "test-vol-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              fmt.Errorf("could not create volume in EC2: %w", errors.New("copyResponse does not contain volume information")),
			expCopyVolumesErr:   errors.New("copyResponse does not contain volume information"),
		},
		{
			name:       "fail: ec2.CreateVolume returned Idempotent Parameter Mismatch error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               fmt.Errorf("could not create volume in EC2: %w", errors.New("an error occurred: IdempotentParameterMismatch")),
			expCreateVolumeErr:   fmt.Errorf("an error occurred: %w", errors.New("IdempotentParameterMismatch")),
		},
		{
			name:       "fail: ec2.CopyVolumes returned Idempotent Parameter Mismatch error",
			volumeName: "vol-test-name-error",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SourceVolumeID:   "test-vol-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              fmt.Errorf("could not create volume in EC2: %w", errors.New("an error occurred: IdempotentParameterMismatch")),
			expCopyVolumesErr:   fmt.Errorf("an error occurred: %w", errors.New("IdempotentParameterMismatch")),
		},
		{
			name:       "fail: ec2.DescribeVolumes error after volume created",
			volumeName: "vol-test-name-error",
			volState:   "creating",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: "",
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               errors.New("timed out waiting for volume to create: DescribeVolumes generic error"),
			expDescVolumeErr:     errors.New("DescribeVolumes generic error"),
		},
		{
			name:       "fail: clone ec2.DescribeVolumes error after volume created",
			volumeName: "vol-test-name-error",
			volState:   "creating",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SourceVolumeID:   "test-vol-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              errors.New("timed out waiting for volume to create: DescribeVolumes generic error"),
			expDescVolumeErr:    errors.New("DescribeVolumes generic error"),
		},
		{
			name:       "fail: Volume is not ready to use, volume stuck in creating status and controller context deadline exceeded",
			volumeName: "vol-test-name-error",
			volState:   "creating",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: "",
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               errors.New("timed out waiting for volume to create: timed out waiting for the condition"),
		},
		{
			name:       "fail: Clone Volume is not ready to use, volume stuck in creating status and controller context deadline exceeded",
			volumeName: "vol-test-name-error",
			volState:   "creating",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "test-vol-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{},
			expErr:              errors.New("timed out waiting for volume to create: timed out waiting for the condition"),
		},
		{
			name:       "success: normal from snapshot",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: expZone,
				SnapshotID:       "snapshot-test",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: expZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expErr:               nil,
		},
		{
			name:       "success: io1 with too low iopsPerGB and AllowIOPSPerGBIncrease",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:          util.GiBToBytes(4),
				Tags:                   map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:             VolumeTypeIO1,
				IOPSPerGB:              1,
				AllowIOPSPerGBIncrease: true,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone io1 with too low iopsPerGB and AllowIOPSPerGBIncrease",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:          util.GiBToBytes(4),
				Tags:                   map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:             VolumeTypeIO1,
				IOPSPerGB:              1,
				AllowIOPSPerGBIncrease: true,
				AvailabilityZone:       defaultZone,
				SourceVolumeID:         "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "fail: invalid StorageClass parameters; specified both IOPS and IOPSPerGb",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO1,
				IOPS:          1,
				IOPSPerGB:     1,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: nil,
			expErr:               errors.New("invalid StorageClass parameters; specify either IOPS or IOPSPerGb, not both"),
		},
		{
			name:       "success: small io1 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO1,
				IOPSPerGB:     10000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(200),
			},
			expErr: nil,
		},
		{
			name:       "success: clone small io1 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(4),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:       VolumeTypeIO1,
				IOPSPerGB:        10000,
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(200),
			},
			expErr: nil,
		},
		{
			name:       "success: large io1 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4000),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO1,
				IOPSPerGB:     10000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4000,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(64000),
			},
			expErr: nil,
		},
		{
			name:       "success: clone large io1 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(4000),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:       VolumeTypeIO1,
				IOPSPerGB:        10000,
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4000,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(64000),
			},
			expErr: nil,
		},
		{
			name:       "success: io2 with too low iopsPerGB and AllowIOPSPerGBIncrease",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:          util.GiBToBytes(4),
				Tags:                   map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:             VolumeTypeIO2,
				IOPSPerGB:              1,
				AllowIOPSPerGBIncrease: true,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone io2 with too low iopsPerGB and AllowIOPSPerGBIncrease",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:          util.GiBToBytes(4),
				Tags:                   map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:             VolumeTypeIO2,
				IOPSPerGB:              1,
				AllowIOPSPerGBIncrease: true,
				AvailabilityZone:       defaultZone,
				SourceVolumeID:         "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: small io2 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2,
				IOPSPerGB:     10000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(4000),
			},
			expErr: nil,
		},
		{
			name:       "success: clone small io2 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(4),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:       VolumeTypeIO2,
				IOPSPerGB:        10000,
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "test-vol-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(4000),
			},
			expErr: nil,
		},
		{
			name:       "success: large io2 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(4000),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2,
				IOPSPerGB:     100000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4000,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(256000),
			},
			expErr: nil,
		},
		{
			name:       "success: clone large io2 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(4000),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:       VolumeTypeIO2,
				IOPSPerGB:        100000,
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "vol-test-name",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4000,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(256000),
			},
			expErr: nil,
		},
		{
			name:       "success: large io2 with too high iopsPerGB",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(3333),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:    VolumeTypeIO2,
				IOPSPerGB:     100000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      3333,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(256000),
			},
			expErr: nil,
		},
		{
			name:       "success: create default volume with throughput",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				Throughput:    250,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Throughput: aws.Int32(250),
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: clone create default volume with throughput",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				Throughput:       250,
				AvailabilityZone: defaultZone,
				SourceVolumeID:   "vol-test-id",
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Throughput: aws.Int32(250),
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expErr: nil,
		},
		{
			name:       "success: multi-attach with IO2",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO2,
				MultiAttachEnabled: true,
				IOPSPerGB:          10000,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(4000),
			},
			expErr: nil,
		},
		{
			name:       "success: multi-attach with IO2A",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO2A,
				MultiAttachEnabled: true,
				IOPS:               100,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: clone multi-attach with IO2",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO2,
				MultiAttachEnabled: true,
				IOPSPerGB:          10000,
				AvailabilityZone:   defaultZone,
				SourceVolumeID:     "vol-test-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(4000),
			},

			expErr: nil,
		},
		{
			name:       "success: multi-attach with IO1",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO1,
				MultiAttachEnabled: true,
				IOPSPerGB:          50,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				Iops: aws.Int32(200),
			},
			expErr: nil,
		},
		{
			name:       "success: clone multi-attach with IO1",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO1,
				MultiAttachEnabled: true,
				IOPSPerGB:          50,
				AvailabilityZone:   defaultZone,
				SourceVolumeID:     "vol-test-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(200),
			},
			expErr: nil,
		},
		{
			name:       "success: clone multi-attach with IO2A",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeIO2A,
				MultiAttachEnabled: true,
				IOPS:               100,
				AvailabilityZone:   defaultZone,
				SourceVolumeID:     "vol-test-id",
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      4,
				AvailabilityZone: defaultZone,
			},
			expCopyVolumesInput: &ec2.CopyVolumesInput{
				Iops: aws.Int32(100),
			},
			expErr: nil,
		},
		{
			name:       "success: create volume from snapshot with initialization rate",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:            util.GiBToBytes(1),
				Tags:                     map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				SnapshotID:               "snapshot-test",
				VolumeInitializationRate: 200,
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				VolumeInitializationRate: aws.Int32(200),
			},
			expErr: nil,
		},
		{
			name:       "success: create volume with TrimOnAttach",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				TrimOnAttach:  string(types.TrimOnAttachEnabled),
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				TrimOnAttach: types.TrimOnAttachEnabled,
			},
			expErr: nil,
		},
		{
			name:       "failure: create volume from snapshot with initialization rate when snapshotID is missing",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:            util.GiBToBytes(1),
				Tags:                     map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeInitializationRate: 200,
			},
			expDisk: nil,
			expCreateVolumeInput: &ec2.CreateVolumeInput{
				VolumeInitializationRate: aws.Int32(200),
			},
			expCreateVolumeErr: errors.New("InvalidParameterCombination"),
			expErr:             fmt.Errorf("could not create volume in EC2: %w", errors.New("InvalidParameterCombination")),
		},
		{
			name:       "failure: multi-attach with GP3 rejected by EC2",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(4),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				VolumeType:         VolumeTypeGP3,
				MultiAttachEnabled: true,
			},
			expDisk:              nil,
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expCreateVolumeErr: &smithy.GenericAPIError{
				Code:    "InvalidParameterCombination",
				Message: "The parameter MultiAttachEnabled is not supported for gp3 volumes",
			},
			expErr: fmt.Errorf("%w: %w", ErrInvalidArgument, &smithy.GenericAPIError{
				Code:    "InvalidParameterCombination",
				Message: "The parameter MultiAttachEnabled is not supported for gp3 volumes",
			}),
		},
		{
			name:       "success: create volume returned volume limit exceeded error, but volume exists",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expCreateVolumeErr: &smithy.GenericAPIError{
				Code:    "VolumeLimitExceeded",
				Message: "Volume limit exceeded",
			},
		},
		{
			name:       "failure: create volume returned volume limit exceeded error, describe returns not found",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expCreateVolumeErr: &smithy.GenericAPIError{
				Code:    "VolumeLimitExceeded",
				Message: "Volume limit exceeded",
			},
			expDescVolumeErr: &smithy.GenericAPIError{
				Code:    "InvalidVolume.NotFound",
				Message: "Volume not found",
			},
			expErr: fmt.Errorf("%w: %w", ErrLimitExceeded, &smithy.GenericAPIError{
				Code:    "VolumeLimitExceeded",
				Message: "Volume limit exceeded",
			}),
		},
		{
			name:       "failure: create volume returned volume limit exceeded error, describe returns existing volume",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: defaultZone,
			},
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expCreateVolumeErr: &smithy.GenericAPIError{
				Code:    "VolumeLimitExceeded",
				Message: "Volume limit exceeded",
			},
		},
		{
			name:       "failure: create volume returned max iops limit exceeded error",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes: util.GiBToBytes(1),
				Tags:          map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
			},
			expDisk:              nil,
			expCreateVolumeInput: &ec2.CreateVolumeInput{},
			expCreateVolumeErr:   errors.New("MaxIOPSLimitExceeded"),
			expErr:               fmt.Errorf("could not create volume in EC2: %w", errors.New("MaxIOPSLimitExceeded")),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			resolvedZone := tc.diskOptions.AvailabilityZone
			if resolvedZone == "" {
				resolvedZone = defaultZone
			}
			if tc.responseZone != "" {
				resolvedZone = tc.responseZone
			}
			resolvedZoneID := tc.diskOptions.AvailabilityZoneID
			if tc.responseZoneID != "" {
				resolvedZoneID = tc.responseZoneID
			}

			volState := tc.volState
			if volState == "" {
				volState = "available"
			}
			snapshot := types.Snapshot{
				SnapshotId: aws.String(tc.diskOptions.SnapshotID),
				VolumeId:   aws.String("snap-test-volume"),
				State:      types.SnapshotStateCompleted,
			}
			ctx, ctxCancel := context.WithDeadline(t.Context(), time.Now().Add(defaultCreateDiskDeadline))
			defer ctxCancel()

			if tc.expCreateVolumeInput != nil {
				mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
					func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
						if input.DryRun != nil && *input.DryRun {
							return nil, dryRunMaxIOPSError(input.VolumeType)
						}
						expectedVolumeType := tc.diskOptions.VolumeType
						if expectedVolumeType == "" {
							expectedVolumeType = VolumeTypeGP3
						}
						if input.VolumeType != types.VolumeType(expectedVolumeType) {
							t.Errorf("Expected volume type %q, got %q", expectedVolumeType, input.VolumeType)
						}
						if got := aws.ToBool(input.MultiAttachEnabled); got != tc.diskOptions.MultiAttachEnabled {
							t.Errorf("Expected multi-attach enabled %t, got %t", tc.diskOptions.MultiAttachEnabled, got)
						}
						if !reflect.DeepEqual(input.Iops, tc.expCreateVolumeInput.Iops) {
							t.Errorf("Expected IOPS %d, got %d", aws.ToInt32(tc.expCreateVolumeInput.Iops), aws.ToInt32(input.Iops))
						}
						if !reflect.DeepEqual(input.Throughput, tc.expCreateVolumeInput.Throughput) {
							t.Errorf("Expected throughput %d, got %d", aws.ToInt32(tc.expCreateVolumeInput.Throughput), aws.ToInt32(input.Throughput))
						}
						expectedZone := tc.diskOptions.AvailabilityZone
						if expectedZone == "" && tc.diskOptions.AvailabilityZoneID == "" {
							expectedZone = defaultZone
						}
						if got := aws.ToString(input.AvailabilityZone); got != expectedZone {
							t.Errorf("Expected availability zone %q, got %q", expectedZone, got)
						}
						if got := aws.ToString(input.AvailabilityZoneId); got != tc.diskOptions.AvailabilityZoneID {
							t.Errorf("Expected availability zone ID %q, got %q", tc.diskOptions.AvailabilityZoneID, got)
						}
						if input.TrimOnAttach != tc.expCreateVolumeInput.TrimOnAttach {
							t.Errorf("Expected TrimOnAttach %q, got %q", tc.expCreateVolumeInput.TrimOnAttach, input.TrimOnAttach)
						}
						return &ec2.CreateVolumeOutput{
							VolumeId:   aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
							Size:       aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
							OutpostArn: aws.String(tc.diskOptions.OutpostArn),
						}, tc.expCreateVolumeErr
					}).MinTimes(1)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
					Volumes: []types.Volume{
						{
							VolumeId:           aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
							Size:               aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
							State:              types.VolumeState(volState),
							AvailabilityZone:   aws.String(resolvedZone),
							AvailabilityZoneId: aws.String(resolvedZoneID),
							OutpostArn:         aws.String(tc.diskOptions.OutpostArn),
						},
					},
				}, tc.expDescVolumeErr).AnyTimes()
				if (tc.expCreateVolumeErr == nil || tc.expCopyVolumesErr == nil) && len(tc.diskOptions.SnapshotID) > 0 {
					mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{Snapshots: []types.Snapshot{snapshot}}, nil).AnyTimes()
				}
				if len(tc.diskOptions.AvailabilityZone) == 0 && len(tc.diskOptions.AvailabilityZoneID) == 0 {
					mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeAvailabilityZonesInput{})).Return(&ec2.DescribeAvailabilityZonesOutput{
						AvailabilityZones: []types.AvailabilityZone{
							{ZoneName: aws.String(defaultZone)},
						},
					}, nil)
				}
			} else if tc.expCopyVolumesInput != nil {
				mockEC2.EXPECT().CopyVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.CopyVolumesInput{}), testutil.EC2Options()).DoAndReturn(
					func(_ context.Context, input *ec2.CopyVolumesInput, _ ...func(*ec2.Options)) (*ec2.CopyVolumesOutput, error) {
						expectedVolumeType := tc.diskOptions.VolumeType
						if expectedVolumeType == "" {
							expectedVolumeType = VolumeTypeGP3
						}
						if input.VolumeType != types.VolumeType(expectedVolumeType) {
							t.Errorf("Expected volume type %q, got %q", expectedVolumeType, input.VolumeType)
						}
						if got := aws.ToBool(input.MultiAttachEnabled); got != tc.diskOptions.MultiAttachEnabled {
							t.Errorf("Expected multi-attach enabled %t, got %t", tc.diskOptions.MultiAttachEnabled, got)
						}
						if !reflect.DeepEqual(input.Iops, tc.expCopyVolumesInput.Iops) {
							t.Errorf("Expected IOPS %d, got %d", aws.ToInt32(tc.expCopyVolumesInput.Iops), aws.ToInt32(input.Iops))
						}
						if !reflect.DeepEqual(input.Throughput, tc.expCopyVolumesInput.Throughput) {
							t.Errorf("Expected throughput %d, got %d", aws.ToInt32(tc.expCopyVolumesInput.Throughput), aws.ToInt32(input.Throughput))
						}
						return &ec2.CopyVolumesOutput{
							Volumes: []types.Volume{
								{
									VolumeId:           aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
									Size:               aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
									State:              types.VolumeState(volState),
									AvailabilityZone:   aws.String(resolvedZone),
									AvailabilityZoneId: aws.String(resolvedZoneID),
									OutpostArn:         aws.String(tc.diskOptions.OutpostArn),
								},
							},
						}, tc.expCopyVolumesErr
					})
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
					Volumes: []types.Volume{
						{
							VolumeId:           aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
							Size:               aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
							State:              types.VolumeState(volState),
							AvailabilityZone:   aws.String(resolvedZone),
							AvailabilityZoneId: aws.String(resolvedZoneID),
							OutpostArn:         aws.String(tc.diskOptions.OutpostArn),
						},
					},
				}, tc.expDescVolumeErr).AnyTimes()
			}

			if tc.expCreateVolumeInput == nil {
				mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
					func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
						if input.DryRun != nil && *input.DryRun {
							return nil, dryRunMaxIOPSError(input.VolumeType)
						}
						return nil, errors.New("unexpected non-dry-run call")
					}).AnyTimes()

				if len(tc.diskOptions.AvailabilityZone) == 0 && len(tc.diskOptions.AvailabilityZoneID) == 0 {
					mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeAvailabilityZonesInput{})).Return(&ec2.DescribeAvailabilityZonesOutput{
						AvailabilityZones: []types.AvailabilityZone{
							{ZoneName: aws.String(defaultZone)},
						},
					}, nil).AnyTimes()
				}
			}

			disk, err := c.CreateDisk(ctx, tc.volumeName, tc.diskOptions)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("CreateDisk() failed: expected no error, got: %v", err)
				} else if tc.expErr.Error() != err.Error() {
					t.Fatalf("CreateDisk() failed: expected error %q, got: %q", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("CreateDisk() failed: expected error, got nothing")
				} else {
					if tc.expDisk.CapacityGiB != disk.CapacityGiB {
						t.Fatalf("CreateDisk() failed: expected capacity %d, got %d", tc.expDisk.CapacityGiB, disk.CapacityGiB)
					}
					if tc.expDisk.VolumeID != disk.VolumeID {
						t.Fatalf("CreateDisk() failed: expected capacity %q, got %q", tc.expDisk.VolumeID, disk.VolumeID)
					}
					if tc.expDisk.AvailabilityZone != disk.AvailabilityZone {
						t.Fatalf("CreateDisk() failed: expected availabilityZone %q, got %q", tc.expDisk.AvailabilityZone, disk.AvailabilityZone)
					}
					if tc.expDisk.AvailabilityZoneID != disk.AvailabilityZoneID {
						t.Fatalf("CreateDisk() failed: expected availabilityZoneID %q, got %q", tc.expDisk.AvailabilityZoneID, disk.AvailabilityZoneID)
					}
					if tc.expDisk.OutpostArn != disk.OutpostArn {
						t.Fatalf("CreateDisk() failed: expected outpoustArn %q, got %q", tc.expDisk.OutpostArn, disk.OutpostArn)
					}
				}
			}

			mockCtrl.Finish()
		})
	}
}

// TestCreateDiskCloneEncrypted verifies Encrypted and KmsKeyId on the
// CopyVolumesInput passed to the SDK are nil when the corresponding
// DiskOptions fields are unset, and match them otherwise.
func TestCreateDiskCloneEncrypted(t *testing.T) {
	t.Parallel()

	const sourceVolumeID = "vol-source-1234"
	const kmsKeyID = "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef"

	testCases := []struct {
		name         string
		diskOptions  *DiskOptions
		expEncrypted *bool
		expKmsKeyID  *string
	}{
		{
			name: "encrypted unset: Encrypted and KmsKeyId omitted from CopyVolumes",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   sourceVolumeID,
			},
			expEncrypted: nil,
			expKmsKeyID:  nil,
		},
		{
			name: "encrypted=true: Encrypted=true on CopyVolumes",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   sourceVolumeID,
				Encrypted:        aws.Bool(true),
			},
			expEncrypted: aws.Bool(true),
			expKmsKeyID:  nil,
		},
		{
			name: "encrypted=false: Encrypted=false on CopyVolumes",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   sourceVolumeID,
				Encrypted:        aws.Bool(false),
			},
			expEncrypted: aws.Bool(false),
			expKmsKeyID:  nil,
		},
		{
			name: "encrypted=true with KmsKeyID: both set on CopyVolumes",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   sourceVolumeID,
				Encrypted:        aws.Bool(true),
				KmsKeyID:         kmsKeyID,
			},
			expEncrypted: aws.Bool(true),
			expKmsKeyID:  aws.String(kmsKeyID),
		},
		{
			name: "encrypted unset with KmsKeyID: KmsKeyId set, Encrypted omitted",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				SourceVolumeID:   sourceVolumeID,
				KmsKeyID:         kmsKeyID,
			},
			expEncrypted: nil,
			expKmsKeyID:  aws.String(kmsKeyID),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(defaultCreateDiskDeadline))
			defer cancel()

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			var capturedInput *ec2.CopyVolumesInput
			mockEC2.EXPECT().CopyVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.CopyVolumesInput{}), testutil.EC2Options()).DoAndReturn(
				func(_ context.Context, input *ec2.CopyVolumesInput, _ ...func(*ec2.Options)) (*ec2.CopyVolumesOutput, error) {
					capturedInput = input
					return &ec2.CopyVolumesOutput{
						Volumes: []types.Volume{
							{
								VolumeId:         aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
								Size:             aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
								State:            types.VolumeState("available"),
								AvailabilityZone: aws.String(tc.diskOptions.AvailabilityZone),
							},
						},
					}, nil
				})
			mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).Return(nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")).AnyTimes()
			mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
				Volumes: []types.Volume{
					{
						VolumeId:         aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
						Size:             aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
						State:            types.VolumeState("available"),
						AvailabilityZone: aws.String(tc.diskOptions.AvailabilityZone),
					},
				},
			}, nil).AnyTimes()

			_, err := c.CreateDisk(ctx, "vol-test-name", tc.diskOptions)
			require.NoError(t, err)
			require.NotNil(t, capturedInput, "CopyVolumes was not called")

			if tc.expEncrypted == nil {
				assert.Nil(t, capturedInput.Encrypted, "Encrypted should be unset")
			} else {
				require.NotNil(t, capturedInput.Encrypted, "Encrypted should be set")
				assert.Equal(t, *tc.expEncrypted, *capturedInput.Encrypted)
			}
			if tc.expKmsKeyID == nil {
				assert.Nil(t, capturedInput.KmsKeyId, "KmsKeyId should be unset")
			} else {
				require.NotNil(t, capturedInput.KmsKeyId, "KmsKeyId should be set")
				assert.Equal(t, *tc.expKmsKeyID, *capturedInput.KmsKeyId)
			}
		})
	}
}

// TestCreateDiskCreateVolumeEncrypted verifies Encrypted on the
// CreateVolumeInput passed to the SDK is nil when DiskOptions.Encrypted is
// nil, and matches it otherwise.
func TestCreateDiskCreateVolumeEncrypted(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		diskOptions  *DiskOptions
		expEncrypted *bool
	}{
		{
			name: "encrypted nil: Encrypted omitted from CreateVolume",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
			},
			expEncrypted: nil,
		},
		{
			name: "encrypted=true: Encrypted=true on CreateVolume",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				Encrypted:        aws.Bool(true),
			},
			expEncrypted: aws.Bool(true),
		},
		{
			name: "encrypted=false: Encrypted=false on CreateVolume",
			diskOptions: &DiskOptions{
				CapacityBytes:    util.GiBToBytes(1),
				Tags:             map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone: defaultZone,
				Encrypted:        aws.Bool(false),
			},
			expEncrypted: aws.Bool(false),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(defaultCreateDiskDeadline))
			defer cancel()

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			var capturedInput *ec2.CreateVolumeInput
			mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
				func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
					if input.DryRun != nil && *input.DryRun {
						return nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")
					}
					capturedInput = input
					return &ec2.CreateVolumeOutput{
						VolumeId: aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
						Size:     aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
					}, nil
				}).MinTimes(1)
			mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
				Volumes: []types.Volume{
					{
						VolumeId:         aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
						Size:             aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
						State:            types.VolumeState("available"),
						AvailabilityZone: aws.String(tc.diskOptions.AvailabilityZone),
					},
				},
			}, nil).AnyTimes()

			_, err := c.CreateDisk(ctx, "vol-test-name", tc.diskOptions)
			require.NoError(t, err)
			require.NotNil(t, capturedInput, "CreateVolume was not called")

			if tc.expEncrypted == nil {
				assert.Nil(t, capturedInput.Encrypted, "Encrypted should be unset")
			} else {
				require.NotNil(t, capturedInput.Encrypted, "Encrypted should be set")
				assert.Equal(t, *tc.expEncrypted, *capturedInput.Encrypted)
			}
		})
	}
}

// Test client error IdempotentParameterMismatch by forcing it to progress twice.
func TestCreateDiskClientToken(t *testing.T) {
	t.Parallel()

	const volumeName = "test-vol-client-token"
	const volumeID = "vol-abcd1234"
	diskOptions := &DiskOptions{
		CapacityBytes:    util.GiBToBytes(1),
		Tags:             map[string]string{VolumeNameTagKey: volumeName, AwsEbsDriverTagKey: "true"},
		AvailabilityZone: defaultZone,
	}

	// Hash of "test-vol-client-token"
	const expectedClientToken1 = "6a1b29bd7c5c5541d9d6baa2938e954fc5739dc77e97facf23590bd13f8582c2"
	// Hash of "test-vol-client-token-2"
	const expectedClientToken2 = "21465f5586388bb8804d0cec2df13c00f9a975c8cddec4bc35e964cdce59015b"
	// Hash of "test-vol-client-token-3"
	const expectedClientToken3 = "1bee5a79d83981c0041df2c414bb02e0c10aeb49343b63f50f71470edbaa736b"

	mockCtrl := gomock.NewController(t)
	mockEC2 := NewMockEC2API(mockCtrl)
	c := newCloud(mockEC2)

	gomock.InOrder(
		mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
				if input.DryRun != nil && *input.DryRun {
					return nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")
				}
				return nil, errors.New("unexpected non-dry-run call")
			}),
		mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
				assert.Equal(t, expectedClientToken1, *input.ClientToken)
				return nil, &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}
			}),
		mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
				assert.Equal(t, expectedClientToken2, *input.ClientToken)
				return nil, &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}
			}),
		mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
				assert.Equal(t, expectedClientToken3, *input.ClientToken)
				return &ec2.CreateVolumeOutput{
					VolumeId: aws.String(volumeID),
					Size:     aws.Int32(util.BytesToGiB(diskOptions.CapacityBytes)),
				}, nil
			}),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{
				{
					VolumeId:         aws.String(volumeID),
					Size:             aws.Int32(util.BytesToGiB(diskOptions.CapacityBytes)),
					State:            types.VolumeState("available"),
					AvailabilityZone: aws.String(diskOptions.AvailabilityZone),
				},
			},
		}, nil).MinTimes(1),
	)

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(defaultCreateDiskDeadline))
	defer cancel()
	for i := range 3 {
		_, err := c.CreateDisk(ctx, volumeName, diskOptions)
		if i < 2 {
			assert.Error(t, err)
		} else {
			assert.NoError(t, err)
		}
	}
}

func TestDeleteDisk(t *testing.T) {
	testCases := []struct {
		name     string
		volumeID string
		expResp  bool
		expErr   error
	}{
		{
			name:     "success: normal",
			volumeID: "vol-test-1234",
			expResp:  true,
			expErr:   nil,
		},
		{
			name:     "fail: DeleteVolume returned generic error",
			volumeID: "vol-test-1234",
			expResp:  false,
			expErr:   errors.New("DeleteVolume generic error"),
		},
		{
			name:     "fail: DeleteVolume returned not found error",
			volumeID: "vol-test-1234",
			expResp:  false,
			expErr:   errors.New("InvalidVolume.NotFound"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			mockEC2.EXPECT().DeleteVolume(testutil.AnyContext(), gomock.Eq(&ec2.DeleteVolumeInput{VolumeId: &tc.volumeID}), testutil.EC2Options()).Return(&ec2.DeleteVolumeOutput{}, tc.expErr)

			ok, err := c.DeleteDisk(ctx, tc.volumeID)
			if err != nil && tc.expErr == nil {
				t.Fatalf("DeleteDisk() failed: expected no error, got: %v", err)
			}

			if err == nil && tc.expErr != nil {
				t.Fatal("DeleteDisk() failed: expected error, got nothing")
			}

			if tc.expResp != ok {
				t.Fatalf("DeleteDisk() failed: expected return %v, got %v", tc.expResp, ok)
			}

			mockCtrl.Finish()
		})
	}
}

func TestAttachDisk(t *testing.T) {
	blockDeviceInUseErr := &smithy.GenericAPIError{
		Code:    "InvalidParameterValue",
		Message: fmt.Sprintf("Invalid value '%s' for unixDevice. Attachment point %s is already in use", defaultPath, defaultPath),
	}

	testCases := []struct {
		name       string
		volumeID   string
		nodeID     string
		nodeID2    string
		path       string
		expErr     error
		cardCounts map[string]int // pre-populated card count cache entries
		mockFunc   func(*MockEC2API, context.Context, string, string, string, string, dm.DeviceManager)
	}{
		{
			name:     "success: AttachVolume normal",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			path:     defaultPath,
			expErr:   nil,
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				volumeRequest := createVolumeRequest(volumeID)
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest := createAttachRequest(volumeID, nodeID, path)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(instanceRequest)).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(attachRequest), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
						Device:     aws.String(path),
						InstanceId: aws.String(nodeID),
						VolumeId:   aws.String(volumeID),
						State:      types.VolumeAttachmentStateAttaching,
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(createDescribeVolumesOutput([]*string{&volumeID}, nodeID, path, "attached"), nil),
				)
			},
		},
		{
			name:     "success: AttachVolume skip likely bad name",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			nodeID2:  defaultNodeID, // Induce second attach
			path:     "/dev/xvdab",
			expErr:   fmt.Errorf("could not attach volume %q to node %q: %w", defaultVolumeID, defaultNodeID, blockDeviceInUseErr),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				volumeRequest := createVolumeRequest(volumeID)
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest1 := createAttachRequest(volumeID, nodeID, defaultPath)
				attachRequest2 := createAttachRequest(volumeID, nodeID, path)

				gomock.InOrder(
					// First call - fail with "already in use" error
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(instanceRequest)).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(attachRequest1), testutil.EC2Options()).Return(nil, blockDeviceInUseErr),

					// Second call - succeed, expect bad device name to be skipped
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(instanceRequest)).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(attachRequest2), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
						Device:     aws.String(path),
						InstanceId: aws.String(nodeID),
						VolumeId:   aws.String(volumeID),
						State:      types.VolumeAttachmentStateAttaching,
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(createDescribeVolumesOutput([]*string{&volumeID}, nodeID, path, "attached"), nil),
				)
			},
		},
		{
			name:     "success: AttachVolume device already assigned",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			path:     defaultPath,
			expErr:   nil,
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				volumeRequest := createVolumeRequest(volumeID)
				instanceRequest := createInstanceRequest(nodeID)

				fakeInstance := newFakeInstance(nodeID, volumeID, path)
				_, err := dm.NewDevice(&fakeInstance, volumeID, new(sync.Map), 1)
				require.NoError(t, err)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), instanceRequest).Return(newDescribeInstancesOutput(nodeID, volumeID), nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(createDescribeVolumesOutput([]*string{&volumeID}, nodeID, path, "attached"), nil))
			},
		},
		{
			name:     "fail: AttachVolume returned generic error",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			path:     defaultPath,
			expErr:   fmt.Errorf("could not attach volume %q to node %q: %w", defaultVolumeID, defaultNodeID, errors.New("AttachVolume error")),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest := createAttachRequest(volumeID, nodeID, path)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), attachRequest, testutil.EC2Options()).Return(nil, errors.New("AttachVolume error")),
				)
			},
		},
		{
			name:     "fail: AttachVolume returned block device already in use error",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			path:     defaultPath,
			expErr:   fmt.Errorf("could not attach volume %q to node %q: %w", defaultVolumeID, defaultNodeID, blockDeviceInUseErr),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest := createAttachRequest(volumeID, nodeID, path)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(ctx, instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(ctx, attachRequest, testutil.EC2Options()).Return(nil, blockDeviceInUseErr),
				)
			},
		},
		{
			name:     "fail: AttachVolume returned attachment limit exceeded error",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			path:     defaultPath,
			expErr: fmt.Errorf("%w: %w", ErrLimitExceeded, &smithy.GenericAPIError{
				Code:    "AttachmentLimitExceeded",
				Message: "Volume attachment limit exceeded",
			}),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest := createAttachRequest(volumeID, nodeID, path)
				attachLimitErr := &smithy.GenericAPIError{
					Code:    "AttachmentLimitExceeded",
					Message: "Volume attachment limit exceeded",
				}

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(ctx, instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(ctx, attachRequest, testutil.EC2Options()).Return(nil, attachLimitErr),
				)
			},
		},

		{
			name:     "success: AttachVolume multi-attach",
			volumeID: defaultVolumeID,
			nodeID:   defaultNodeID,
			nodeID2:  "node-1239",
			path:     defaultPath,
			expErr:   nil,
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				volumeRequest := createVolumeRequest(volumeID)
				instanceRequest := createInstanceRequest(nodeID)
				attachRequest := createAttachRequest(volumeID, nodeID, path)

				createInstanceRequest2 := createInstanceRequest(nodeID2)
				attachRequest2 := createAttachRequest(volumeID, nodeID2, path)

				dvOutput := &ec2.DescribeVolumesOutput{
					Volumes: []types.Volume{
						{
							VolumeId: aws.String(volumeID),
							Attachments: []types.VolumeAttachment{
								{
									Device:     aws.String(path),
									InstanceId: aws.String(nodeID),
									State:      types.VolumeAttachmentStateAttached,
								},
								{
									Device:     aws.String(path),
									InstanceId: aws.String(nodeID2),
									State:      types.VolumeAttachmentStateAttached,
								},
							},
						},
					},
				}

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(ctx, gomock.Eq(instanceRequest)).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().AttachVolume(ctx, gomock.Eq(attachRequest), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
						Device:     aws.String(path),
						InstanceId: aws.String(nodeID),
						VolumeId:   aws.String(volumeID),
						State:      types.VolumeAttachmentStateAttaching,
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(ctx, gomock.Eq(volumeRequest)).Return(createDescribeVolumesOutput([]*string{&volumeID}, nodeID, path, "attached"), nil),

					mockEC2.EXPECT().DescribeInstances(ctx, gomock.Eq(createInstanceRequest2)).Return(newDescribeInstancesOutput(nodeID2), nil),
					mockEC2.EXPECT().AttachVolume(ctx, gomock.Eq(attachRequest2), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
						Device:     aws.String(path),
						InstanceId: aws.String(nodeID2),
						VolumeId:   aws.String(volumeID),
						State:      types.VolumeAttachmentStateAttaching,
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(ctx, gomock.Eq(volumeRequest)).Return(dvOutput, nil),
				)
			},
		},
		{
			name:       "success: AttachVolume with card index",
			volumeID:   defaultVolumeID,
			nodeID:     defaultNodeID,
			path:       defaultPath,
			expErr:     nil,
			cardCounts: map[string]int{"r8gb.48xlarge": 2},
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID, nodeID2, path string, dm dm.DeviceManager) {
				instanceRequest := createInstanceRequest(nodeID)

				// Create a fake instance with card index to trigger card index logic
				// Must use r8gb.48xlarge instance type which has 2 cards
				fakeInstance := &types.Instance{
					InstanceId:   aws.String(nodeID),
					InstanceType: "r8gb.48xlarge",
					BlockDeviceMappings: []types.InstanceBlockDeviceMapping{
						{
							DeviceName: aws.String("/dev/xvda"),
							Ebs: &types.EbsInstanceBlockDevice{
								VolumeId:     aws.String("vol-existing"),
								EbsCardIndex: aws.Int32(0),
							},
						},
					},
				}

				attachRequestWithCardIndex := createAttachRequestWithCardIndex(volumeID, nodeID, path, aws.Int32(1))

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(instanceRequest)).Return(&ec2.DescribeInstancesOutput{
						Reservations: []types.Reservation{
							{
								Instances: []types.Instance{*fakeInstance},
							},
						},
					}, nil),
					mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(attachRequestWithCardIndex), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
						Device:       aws.String(path),
						InstanceId:   aws.String(nodeID),
						VolumeId:     aws.String(volumeID),
						State:        types.VolumeAttachmentStateAttaching,
						EbsCardIndex: aws.Int32(1),
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
						Volumes: []types.Volume{
							{
								VolumeId: aws.String(volumeID),
								Attachments: []types.VolumeAttachment{
									{
										Device:       aws.String(path),
										InstanceId:   aws.String(nodeID),
										State:        types.VolumeAttachmentStateAttached,
										EbsCardIndex: aws.Int32(1),
									},
								},
							},
						},
					}, nil),
				)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)

			// Non-HyperPod AttachDisk calls cloud.getCardCount → DescribeInstanceTypes.
			// Default mock returns 1 card (no multi-card behavior).
			mockEC2.EXPECT().DescribeInstanceTypes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeInstanceTypesInput{})).Return(&ec2.DescribeInstanceTypesOutput{
				InstanceTypes: []types.InstanceTypeInfo{{EbsInfo: &types.EbsInfo{}}},
			}, nil).AnyTimes()

			c := newCloud(mockEC2)
			cloudInstance, ok := c.(*cloud)
			if !ok {
				t.Fatalf("could not assert c as type cloud, %v", c)
			}

			// Pre-populate card count cache for tests that need specific values
			for instanceType, count := range tc.cardCounts {
				cloudInstance.cardCountCache.Set(instanceType, &count)
			}

			ctx := t.Context()
			deviceManager := cloudInstance.dm

			tc.mockFunc(mockEC2, ctx, tc.volumeID, tc.nodeID, tc.nodeID2, tc.path, deviceManager)

			devicePath, err := c.AttachDisk(ctx, tc.volumeID, tc.nodeID, true)

			if tc.expErr != nil {
				require.Error(t, err)
				assert.Equal(t, tc.expErr, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.path, devicePath)
			}

			if tc.nodeID2 != "" {
				devicePath, err := c.AttachDisk(ctx, tc.volumeID, tc.nodeID2, true)
				require.NoError(t, err)
				assert.Equal(t, tc.path, devicePath)
			}

			mockCtrl.Finish()
		})
	}

	hyperPodTestCases := []struct {
		name          string
		volumeID      string
		nodeID        string
		knownSingleAZ bool
		setupMocks    func(*MockEC2API, *MockSageMakerAPI, string, string)
		expDevice     string
		expErr        error
	}{
		{
			name:     "success: HyperPod AttachVolume normal",
			volumeID: "vol-test",
			nodeID:   "hyperpod-123456789012-i-1234567890",
			setupMocks: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				instanceID := getInstanceIDFromHyperPodNode(nodeID)

				// Setup SageMaker mock
				mockSM.EXPECT().AttachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.AttachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/123456789012"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(&sagemaker.AttachClusterNodeVolumeOutput{
					DeviceName: aws.String("/dev/xvdba"),
					Status:     smtypes.VolumeAttachmentStatusAttached,
				}, nil)

				// Setup EC2 mock for volume state checking
				volumeRequest := createVolumeRequest(volumeID)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(
					createDescribeVolumesOutput([]*string{aws.String(volumeID)}, instanceID, "/dev/xvdba", "attached"),
					nil,
				).MinTimes(1)
			},
			expDevice: "/dev/xvdba",
			expErr:    nil,
		},
		{
			name:          "fail: HyperPod attachment limit exceeded",
			volumeID:      "vol-test",
			nodeID:        "hyperpod-cluster1-i-1234567890",
			knownSingleAZ: true,
			setupMocks: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().AttachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.AttachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, &smithy.GenericAPIError{
					Code:    "ValidationException",
					Message: "HyperPod - Ec2ErrCode: AttachmentLimitExceeded : Ec2ErrMsg: Volume attachment limit exceeded",
				})
			},
			expErr: errors.New("limit exceeded: api error ValidationException: HyperPod - Ec2ErrCode: AttachmentLimitExceeded : Ec2ErrMsg: Volume attachment limit exceeded"),
		},
		{
			name:          "fail: HyperPod attachment generic error",
			volumeID:      "vol-test",
			nodeID:        "hyperpod-cluster1-i-1234567890",
			knownSingleAZ: true,
			setupMocks: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().AttachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.AttachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, errors.New("AttachVolume error"))
			},
			expErr: errors.New("could not attach volume \"vol-test\" to node \"hyperpod-cluster1-i-1234567890\": AttachVolume error"),
		},
	}

	for _, tc := range hyperPodTestCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create mock EC2 client (needed for base cloud struct)
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)

			// Create mock SageMaker client
			mockSM := NewMockSageMakerAPI(mockCtrl)

			// Create cloud with both mocks
			c := &cloud{
				region:    "us-west-2",
				accountID: "123456789012",
				ec2:       mockEC2,
				sm:        mockSM,
				dm:        dm.NewDeviceManager(),
				rm:        newRetryManager(),
				vwp:       testVolumeWaitParameters(),
			}

			tc.setupMocks(mockEC2, mockSM, tc.volumeID, tc.nodeID)

			ctx := t.Context()
			devicePath, err := c.AttachDisk(ctx, tc.volumeID, tc.nodeID, tc.knownSingleAZ)

			// Verify results
			if tc.expErr != nil {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expErr.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expDevice, devicePath)
			}

			mockCtrl.Finish()
		})
	}
}

func TestAttachDiskRejectsMultiAZHyperPod(t *testing.T) {
	const volumeID = "vol-test"
	const nodeID = "hyperpod-cluster1-i-1234567890"

	mockEC2 := NewMockEC2API(gomock.NewController(t))
	mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(volumeID))).Return(&ec2.DescribeVolumesOutput{
		Volumes: []types.Volume{
			{
				VolumeId: aws.String(volumeID),
				MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
					ConfigurationType: types.MultiAzConfigurationTypeMultiAz1,
				},
			},
		},
	}, nil)

	c := newCloud(mockEC2)
	_, err := c.AttachDisk(t.Context(), volumeID, nodeID, false)
	require.ErrorIs(t, err, ErrInvalidArgument)
	assert.Contains(t, err.Error(), "Multi-AZ volumes cannot attach to HyperPod nodes")
}

func TestAttachDiskFailsOverMultiAZVolume(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockEC2 := NewMockEC2API(mockCtrl)
	c, ok := newCloud(mockEC2).(*cloud)
	require.True(t, ok)

	volume := func(activeZone string, attachments []types.VolumeAttachment) *ec2.DescribeVolumesOutput {
		return &ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{
				{
					VolumeId:         aws.String(defaultVolumeID),
					AvailabilityZone: aws.String(activeZone),
					Attachments:      attachments,
					MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
						ConfigurationType: types.MultiAzConfigurationTypeMultiAz1,
						StandbyAvailabilityZones: []types.StandbyVolumeAvailabilityZone{
							{AvailabilityZone: aws.String("us-east-1b")},
						},
					},
				},
			},
		}
	}

	gomock.InOrder(
		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(createInstanceRequest(defaultNodeID))).Return(&ec2.DescribeInstancesOutput{
			Reservations: []types.Reservation{
				{
					Instances: []types.Instance{
						{
							InstanceId: aws.String(defaultNodeID),
							Placement:  &types.Placement{AvailabilityZone: aws.String("us-east-1b")},
						},
					},
				},
			},
		}, nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(volume("us-east-1a", nil), nil),
		mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
			VolumeId:                     aws.String(defaultVolumeID),
			SourceActiveAvailabilityZone: aws.String("us-east-1a"),
		}), testutil.EC2Options()).Return(&ec2.FailoverVolumesOutput{}, nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(volume("us-east-1b", nil), nil),
		mockEC2.EXPECT().DescribeInstanceTypes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeInstanceTypesInput{})).Return(&ec2.DescribeInstanceTypesOutput{
			InstanceTypes: []types.InstanceTypeInfo{{EbsInfo: &types.EbsInfo{}}},
		}, nil),
		mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(createAttachRequest(defaultVolumeID, defaultNodeID, defaultPath)), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{
			Device:     aws.String(defaultPath),
			InstanceId: aws.String(defaultNodeID),
			VolumeId:   aws.String(defaultVolumeID),
			State:      types.VolumeAttachmentStateAttaching,
		}, nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(volume("us-east-1b", []types.VolumeAttachment{
			{
				Device:     aws.String(defaultPath),
				InstanceId: aws.String(defaultNodeID),
				State:      types.VolumeAttachmentStateAttached,
			},
		}), nil),
	)

	devicePath, err := c.AttachDisk(t.Context(), defaultVolumeID, defaultNodeID, false)
	require.NoError(t, err)
	assert.Equal(t, defaultPath, devicePath)
}

func TestAttachDiskMultiAZCheckVolumeNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockEC2 := NewMockEC2API(mockCtrl)
	c := newCloud(mockEC2)

	gomock.InOrder(
		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(createInstanceRequest(defaultNodeID))).Return(newDescribeInstancesOutput(defaultNodeID), nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(nil, &smithy.GenericAPIError{
			Code:    "InvalidVolume.NotFound",
			Message: "volume not found",
		}),
	)

	_, err := c.AttachDisk(t.Context(), defaultVolumeID, defaultNodeID, false)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestAttachDiskProbesVolumeWithoutMultiAZMarker(t *testing.T) {
	mockEC2 := NewMockEC2API(gomock.NewController(t))
	c := newCloud(mockEC2)

	gomock.InOrder(
		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(createInstanceRequest(defaultNodeID))).Return(newDescribeInstancesOutput(defaultNodeID), nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(&ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{{VolumeId: aws.String(defaultVolumeID)}},
		}, nil),
		mockEC2.EXPECT().DescribeInstanceTypes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeInstanceTypesInput{})).Return(&ec2.DescribeInstanceTypesOutput{
			InstanceTypes: []types.InstanceTypeInfo{{EbsInfo: &types.EbsInfo{}}},
		}, nil),
		mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(createAttachRequest(defaultVolumeID, defaultNodeID, defaultPath)), testutil.EC2Options()).Return(&ec2.AttachVolumeOutput{}, nil),
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(createVolumeRequest(defaultVolumeID))).Return(
			createDescribeVolumesOutput([]*string{aws.String(defaultVolumeID)}, defaultNodeID, defaultPath, string(types.VolumeAttachmentStateAttached)),
			nil,
		),
	)

	devicePath, err := c.AttachDisk(t.Context(), defaultVolumeID, defaultNodeID, false)
	require.NoError(t, err)
	assert.Equal(t, defaultPath, devicePath)
}

func TestDetachDisk(t *testing.T) {
	testCases := []struct {
		name     string
		volumeID string
		nodeID   string
		expErr   error
		mockFunc func(*MockEC2API, context.Context, string, string)
	}{
		{
			name:     "success: DetachDisk normal",
			volumeID: "vol-test-1234",
			nodeID:   "node-1234",
			expErr:   nil,
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID string) {
				volumeRequest := createVolumeRequest(volumeID)
				instanceRequest := createInstanceRequest(nodeID)
				detachRequest := createDetachRequest(volumeID, nodeID)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().DetachVolume(testutil.AnyContext(), detachRequest, testutil.EC2Options()).Return(nil, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(createDescribeVolumesOutput([]*string{&volumeID}, nodeID, "", "detached"), nil),
				)
			},
		},
		{
			name:     "fail: DetachVolume returned generic error",
			volumeID: "vol-test-1234",
			nodeID:   "node-1234",
			expErr:   fmt.Errorf("could not detach volume %q from node %q: %w", defaultVolumeID, defaultNodeID, errors.New("DetachVolume error")),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID string) {
				instanceRequest := createInstanceRequest(nodeID)
				detachRequest := createDetachRequest(volumeID, nodeID)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().DetachVolume(testutil.AnyContext(), detachRequest, testutil.EC2Options()).Return(nil, errors.New("DetachVolume error")),
				)
			},
		},
		{
			name:     "fail: DetachVolume returned not found error",
			volumeID: "vol-test-1234",
			nodeID:   "node-1234",
			expErr:   fmt.Errorf("could not detach volume %q from node %q: %w", defaultVolumeID, defaultNodeID, ErrNotFound),
			mockFunc: func(mockEC2 *MockEC2API, ctx context.Context, volumeID, nodeID string) {
				instanceRequest := createInstanceRequest(nodeID)
				detachRequest := createDetachRequest(volumeID, nodeID)

				gomock.InOrder(
					mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), instanceRequest).Return(newDescribeInstancesOutput(nodeID), nil),
					mockEC2.EXPECT().DetachVolume(testutil.AnyContext(), detachRequest, testutil.EC2Options()).Return(nil, ErrNotFound),
				)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			tc.mockFunc(mockEC2, ctx, tc.volumeID, tc.nodeID)

			err := c.DetachDisk(ctx, tc.volumeID, tc.nodeID)

			if tc.expErr != nil {
				require.Error(t, err)
				assert.Equal(t, tc.expErr, err)
			} else {
				require.NoError(t, err)
			}

			mockCtrl.Finish()
		})
	}

	hyperPodTestCases := []struct {
		name     string
		volumeID string
		nodeID   string
		mockFunc func(*MockEC2API, *MockSageMakerAPI, string, string)
		expErr   error
	}{
		{
			name:     "success: HyperPod DetachVolume normal",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				instanceID := getInstanceIDFromHyperPodNode(nodeID)

				// Setup SageMaker mock
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(&sagemaker.DetachClusterNodeVolumeOutput{
					Status: smtypes.VolumeAttachmentStatusDetached,
				}, nil)

				// Setup EC2 mock for volume state checking
				volumeRequest := createVolumeRequest(volumeID)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(
					createDescribeVolumesOutput([]*string{aws.String(volumeID)}, instanceID, "", "detached"),
					nil,
				).MinTimes(1)
			},
			expErr: nil,
		},
		{
			name:     "fail: HyperPod DetachVolume returned generic error",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, errors.New("DetachVolume error"))
			},
			expErr: errors.New("could not detach volume \"vol-test\" from node \"hyperpod-cluster1-i-1234567890\": DetachVolume error"),
		},
		{
			name:     "fail: HyperPod DetachVolume returned IncorrectState error",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, &smithy.GenericAPIError{
					Code:    "ValidationException",
					Message: "HyperPod - Ec2ErrCode: IncorrectState : Ec2ErrMsg: State is not correct",
				})
			},
			expErr: ErrNotFound,
		},
		{
			name:     "fail: HyperPod DetachVolume returned InvalidAttachment.NotFound error",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, &smithy.GenericAPIError{
					Code:    "ValidationException",
					Message: "HyperPod - Ec2ErrCode: InvalidAttachment.NotFound : Ec2ErrMsg: Attachment not found",
				})
			},
			expErr: ErrNotFound,
		},
		{
			name:     "fail: HyperPod DetachVolume returned InvalidVolume.NotFound error",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock to return error
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(nil, &smithy.GenericAPIError{
					Code:    "ValidationException",
					Message: "HyperPod - Ec2ErrCode: InvalidVolume.NotFound : Ec2ErrMsg: Volume not found",
				})
			},
			expErr: ErrNotFound,
		},
		{
			name:     "fail: HyperPod detachment timeout",
			volumeID: "vol-test",
			nodeID:   "hyperpod-cluster1-i-1234567890",
			mockFunc: func(mockEC2 *MockEC2API, mockSM *MockSageMakerAPI, volumeID, nodeID string) {
				// Setup SageMaker mock
				instanceID := getInstanceIDFromHyperPodNode(nodeID)
				mockSM.EXPECT().DetachClusterNodeVolume(
					testutil.AnyContext(),
					gomock.Eq(&sagemaker.DetachClusterNodeVolumeInput{
						ClusterArn: aws.String("arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1"),
						NodeId:     aws.String(instanceID),
						VolumeId:   aws.String(volumeID),
					}),
				).Return(&sagemaker.DetachClusterNodeVolumeOutput{
					Status: smtypes.VolumeAttachmentStatusDetaching,
				}, nil)

				// Setup EC2 mock to simulate timeout by always returning "attached"
				volumeRequest := createVolumeRequest(volumeID)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), volumeRequest).Return(
					createDescribeVolumesOutput([]*string{aws.String(volumeID)}, "", "", "attached"),
					nil,
				).MinTimes(1)
			},
			expErr: errors.New("error waiting for volume detachment: timed out waiting for the condition"),
		},
	}

	// Run HyperPod test cases
	for _, tc := range hyperPodTestCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create mock controllers
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			// Create mock clients
			mockEC2 := NewMockEC2API(mockCtrl)
			mockSM := NewMockSageMakerAPI(mockCtrl)

			// Setup mocks
			tc.mockFunc(mockEC2, mockSM, tc.volumeID, tc.nodeID)

			// Create cloud with mocks
			c := &cloud{
				region:    "us-west-2",
				accountID: "123456789012",
				ec2:       mockEC2,
				sm:        mockSM,
				dm:        dm.NewDeviceManager(),
				rm:        newRetryManager(),
				vwp:       testVolumeWaitParameters(),
			}

			ctx := t.Context()
			err := c.DetachDisk(ctx, tc.volumeID, tc.nodeID)

			// Verify results
			if tc.expErr != nil {
				require.Error(t, err)
				assert.Equal(t, tc.expErr.Error(), err.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetDiskByName(t *testing.T) {
	testCases := []struct {
		name               string
		volumeName         string
		volumeCapacity     int64
		availabilityZone   string
		availabilityZoneID string
		outpostArn         string
		expErr             error
	}{
		{
			name:             "success: normal",
			volumeName:       "vol-test-1234",
			volumeCapacity:   util.GiBToBytes(1),
			availabilityZone: expZone,
			expErr:           nil,
		},
		{
			name:               "success: zone ID",
			volumeName:         "vol-test-1234",
			volumeCapacity:     util.GiBToBytes(1),
			availabilityZone:   expZone,
			availabilityZoneID: expZoneID,
		},
		{
			name:             "success: outpost volume",
			volumeName:       "vol-test-1234",
			volumeCapacity:   util.GiBToBytes(1),
			availabilityZone: expZone,
			outpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			expErr:           nil,
		},
		{
			name:           "fail: DescribeVolumes returned generic error",
			volumeName:     "vol-test-1234",
			volumeCapacity: util.GiBToBytes(1),
			expErr:         errors.New("DescribeVolumes generic error"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			vol := types.Volume{
				VolumeId:           aws.String(tc.volumeName),
				Size:               aws.Int32(util.BytesToGiB(tc.volumeCapacity)),
				AvailabilityZone:   aws.String(tc.availabilityZone),
				AvailabilityZoneId: aws.String(tc.availabilityZoneID),
				OutpostArn:         aws.String(tc.outpostArn),
				Tags: []types.Tag{
					{
						Key:   aws.String(VolumeNameTagKey),
						Value: aws.String(tc.volumeName),
					},
				},
			}

			ctx := t.Context()
			mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{vol}}, tc.expErr)

			disk, err := c.GetDiskByName(ctx, tc.volumeName, tc.volumeCapacity)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("GetDiskByName() failed: expected no error, got: %v", err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("GetDiskByName() failed: expected error, got nothing")
				}
				if disk.CapacityGiB != util.BytesToGiB(tc.volumeCapacity) {
					t.Fatalf("GetDiskByName() failed: expected capacity %d, got %d", util.BytesToGiB(tc.volumeCapacity), disk.CapacityGiB)
				}
				if tc.availabilityZone != disk.AvailabilityZone {
					t.Fatalf("GetDiskByName() failed: expected availabilityZone %q, got %q", tc.availabilityZone, disk.AvailabilityZone)
				}
				if tc.availabilityZoneID != disk.AvailabilityZoneID {
					t.Fatalf("GetDiskByName() failed: expected availabilityZoneID %q, got %q", tc.availabilityZoneID, disk.AvailabilityZoneID)
				}
				if tc.outpostArn != disk.OutpostArn {
					t.Fatalf("GetDiskByName() failed: expected outpostArn %q, got %q", tc.outpostArn, disk.OutpostArn)
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestGetDiskByID(t *testing.T) {
	testCases := []struct {
		name               string
		volumeID           string
		availabilityZone   string
		availabilityZoneID string
		outpostArn         string
		attachments        []types.VolumeAttachment
		expDisk            *Disk
		expErr             error
	}{
		{
			name:             "success: normal",
			volumeID:         "vol-test-1234",
			availabilityZone: expZone,
			attachments:      []types.VolumeAttachment{},
			expDisk: &Disk{
				VolumeID:         "vol-test-1234",
				AvailabilityZone: expZone,
			},
			expErr: nil,
		},
		{
			name:               "success: zone ID",
			volumeID:           "vol-test-1234",
			availabilityZone:   expZone,
			availabilityZoneID: expZoneID,
			expDisk: &Disk{
				VolumeID:           "vol-test-1234",
				AvailabilityZone:   expZone,
				AvailabilityZoneID: expZoneID,
			},
		},
		{
			name:             "success: outpost volume",
			volumeID:         "vol-test-1234",
			availabilityZone: expZone,
			outpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			attachments:      []types.VolumeAttachment{},
			expDisk: &Disk{
				VolumeID:         "vol-test-1234",
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			},
			expErr: nil,
		},
		{
			name:             "success: attached instance list",
			volumeID:         "vol-test-1234",
			availabilityZone: expZone,
			outpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
			attachments: []types.VolumeAttachment{
				{
					InstanceId: aws.String("test-instance"),
					State:      types.VolumeAttachmentStateAttached,
				},
			},
			expDisk: &Disk{
				VolumeID:         "vol-test-1234",
				AvailabilityZone: expZone,
				OutpostArn:       "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0",
				Attachments:      []string{"test-instance"},
			},
			expErr: nil,
		},
		{
			name:     "fail: DescribeVolumes returned generic error",
			volumeID: "vol-test-1234",
			expErr:   errors.New("DescribeVolumes generic error"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()

			mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(
				&ec2.DescribeVolumesOutput{
					Volumes: []types.Volume{
						{
							VolumeId:           aws.String(tc.volumeID),
							AvailabilityZone:   aws.String(tc.availabilityZone),
							AvailabilityZoneId: aws.String(tc.availabilityZoneID),
							OutpostArn:         aws.String(tc.outpostArn),
							Attachments:        tc.attachments,
						},
					},
				},
				tc.expErr,
			)

			disk, err := c.GetDiskByID(ctx, tc.volumeID)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("GetDiskByID() failed: expected no error, got: %v", err)
				}
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("GetDiskByID() failed: expected error %q, got %q", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("GetDiskByID() failed: expected error, got nothing")
				}
				if disk.VolumeID != tc.expDisk.VolumeID {
					t.Fatalf("GetDiskByID() failed: expected volume ID %q, got %q", tc.expDisk.VolumeID, disk.VolumeID)
				}
				if disk.AvailabilityZone != tc.expDisk.AvailabilityZone {
					t.Fatalf("GetDiskByID() failed: expected availability zone %q, got %q", tc.expDisk.AvailabilityZone, disk.AvailabilityZone)
				}
				if disk.AvailabilityZoneID != tc.expDisk.AvailabilityZoneID {
					t.Fatalf("GetDiskByID() failed: expected availability zone ID %q, got %q", tc.expDisk.AvailabilityZoneID, disk.AvailabilityZoneID)
				}
				if disk.OutpostArn != tc.expDisk.OutpostArn {
					t.Fatalf("GetDiskByID() failed: expected outpost ARN %q, got %q", tc.expDisk.OutpostArn, disk.OutpostArn)
				}
				if len(disk.Attachments) != len(tc.expDisk.Attachments) {
					t.Fatalf("GetDiskByID() failed: expected attachments length %d, got %d", len(tc.expDisk.Attachments), len(disk.Attachments))
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestGetInstanceIDFromHyperPodNode(t *testing.T) {
	tests := []struct {
		name   string
		nodeID string
		expID  string
	}{
		{
			name:   "success: valid hyperpod node ID",
			nodeID: "hyperpod-abc123-i-0123456789abcdef0",
			expID:  "i-0123456789abcdef0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getInstanceIDFromHyperPodNode(tt.nodeID)
			assert.Equal(t, tt.expID, result)
		})
	}
}

func TestBuildHyperPodClusterArn(t *testing.T) {
	testCases := []struct {
		name        string
		nodeID      string
		region      string
		accountID   string
		expectedArn string
	}{
		{
			name:        "success: valid HyperPod node",
			nodeID:      "hyperpod-abc123-i-1234567890abcdef0",
			region:      "test-region",
			accountID:   "123456789012",
			expectedArn: "arn:aws:sagemaker:test-region:123456789012:cluster/abc123",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			result := buildHyperPodClusterArn(tc.nodeID, tc.region, tc.accountID)
			assert.Equal(t, tc.expectedArn, result)
		})
	}
}

func TestGetInstanceIDFromAssociatedResource(t *testing.T) {
	tests := []struct {
		name        string
		arn         string
		expectedID  string
		expectError bool
	}{
		{
			name:       "valid ARN",
			arn:        "arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1-i-1234567890abcdef0",
			expectedID: "i-1234567890abcdef0",
		},
		{
			name:        "invalid ARN format - too few parts",
			arn:         "invalid",
			expectError: true,
		},
		{
			name:        "invalid instance ID format",
			arn:         "arn:aws:sagemaker:us-west-2:123456789012:cluster/cluster1-invalid-id",
			expectError: true,
		},
		{
			name:        "empty ARN",
			arn:         "",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getInstanceIDFromAssociatedResource(tt.arn)
			if (err != nil) != tt.expectError {
				t.Errorf("getInstanceIDFromAssociatedResource() error = %v, expectError %v", err, tt.expectError)
				return
			}
			if got != tt.expectedID {
				t.Errorf("getInstanceIDFromAssociatedResource() = %v, expectedID %v", got, tt.expectedID)
			}
		})
	}
}

func TestCreateSnapshot(t *testing.T) {
	testCases := []struct {
		name            string
		snapshotName    string
		snapshotOptions *SnapshotOptions
		expSnapshot     *Snapshot
		expErr          error
	}{
		{
			name:         "success: normal",
			snapshotName: "snap-test-name",
			snapshotOptions: &SnapshotOptions{
				Tags: map[string]string{
					SnapshotNameTagKey: "snap-test-name",
					AwsEbsDriverTagKey: "true",
					"extra-tag-key":    "extra-tag-value",
				},
			},
			expSnapshot: &Snapshot{
				SnapshotID:     "snap-test-name",
				SourceVolumeID: "snap-test-volume",
				Size:           10,
				ReadyToUse:     true,
			},
			expErr: nil,
		},
		{
			name:         "success: outpost",
			snapshotName: "snap-test-name",
			snapshotOptions: &SnapshotOptions{
				Tags: map[string]string{
					SnapshotNameTagKey: "snap-test-name",
					AwsEbsDriverTagKey: "true",
					"extra-tag-key":    "extra-tag-value",
				},
				OutpostArn: "arn:aws:outposts:us-east-1:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			},
			expSnapshot: &Snapshot{
				SnapshotID:     "snap-test-name",
				SourceVolumeID: "snap-test-volume",
				Size:           10,
				ReadyToUse:     true,
			},
			expErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()

			mockEC2.EXPECT().CreateSnapshot(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateSnapshotInput{}), testutil.EC2Options()).DoAndReturn(
				func(ctx context.Context, input *ec2.CreateSnapshotInput, optFns ...func(*ec2.Options)) (*ec2.CreateSnapshotOutput, error) {
					if input.VolumeId == nil || *input.VolumeId != tc.expSnapshot.SourceVolumeID {
						t.Errorf("Unexpected VolumeId. Expected: %s, Actual: %s", tc.expSnapshot.SourceVolumeID, aws.ToString(input.VolumeId))
					}
					if input.Description == nil || *input.Description != "Created by AWS EBS CSI driver for volume "+tc.expSnapshot.SourceVolumeID {
						t.Errorf("Unexpected Description. Expected: %s, Actual: %s", "Created by AWS EBS CSI driver for volume "+tc.expSnapshot.SourceVolumeID, aws.ToString(input.Description))
					}
					if len(input.TagSpecifications) != 1 {
						t.Errorf("Unexpected number of TagSpecifications. Expected: 1, Actual: %d", len(input.TagSpecifications))
					} else {
						for expectedTagKey, expectedTagValue := range tc.snapshotOptions.Tags {
							found := false
							for _, actualTag := range input.TagSpecifications[0].Tags {
								if aws.ToString(actualTag.Key) == expectedTagKey && aws.ToString(actualTag.Value) == expectedTagValue {
									found = true
									break
								}
							}
							if !found {
								t.Errorf("Expected tag not found. Key: %s, Value: %s", expectedTagKey, expectedTagValue)
							}
						}
					}
					return &ec2.CreateSnapshotOutput{
						SnapshotId: &tc.expSnapshot.SnapshotID,
						VolumeId:   &tc.expSnapshot.SourceVolumeID,
						VolumeSize: aws.Int32(tc.expSnapshot.Size),
						StartTime:  aws.Time(tc.expSnapshot.CreationTime),
						State:      types.SnapshotStateCompleted,
					}, tc.expErr
				},
			)

			snapshot, err := c.CreateSnapshot(ctx, tc.expSnapshot.SourceVolumeID, tc.snapshotOptions)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("CreateSnapshot() failed: expected no error, got: %v", err)
				}
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("CreateSnapshot() failed: expected error %q, got %q", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("CreateSnapshot() failed: expected error, got nothing")
				}
				if snapshot.SnapshotID != tc.expSnapshot.SnapshotID {
					t.Fatalf("CreateSnapshot() failed: expected snapshot ID %q, got %q", tc.expSnapshot.SnapshotID, snapshot.SnapshotID)
				}
				if snapshot.SourceVolumeID != tc.expSnapshot.SourceVolumeID {
					t.Fatalf("CreateSnapshot() failed: expected source volume ID %q, got %q", tc.expSnapshot.SourceVolumeID, snapshot.SourceVolumeID)
				}
				if snapshot.Size != tc.expSnapshot.Size {
					t.Fatalf("CreateSnapshot() failed: expected size %d, got %d", tc.expSnapshot.Size, snapshot.Size)
				}
				if snapshot.ReadyToUse != tc.expSnapshot.ReadyToUse {
					t.Fatalf("CreateSnapshot() failed: expected ready to use %t, got %t", tc.expSnapshot.ReadyToUse, snapshot.ReadyToUse)
				}
			}
			mockCtrl.Finish()
		})
	}
}

func TestEnableFastSnapshotRestores(t *testing.T) {
	testCases := []struct {
		name              string
		snapshotID        string
		availabilityZones []string
		expOutput         *ec2.EnableFastSnapshotRestoresOutput
		expErr            error
	}{
		{
			name:              "success: normal",
			snapshotID:        "snap-test-id",
			availabilityZones: []string{"us-west-2a", "us-west-2b"},
			expOutput: &ec2.EnableFastSnapshotRestoresOutput{
				Successful: []types.EnableFastSnapshotRestoreSuccessItem{{
					AvailabilityZone: aws.String("us-west-2a,us-west-2b"),
					SnapshotId:       aws.String("snap-test-id")}},
				Unsuccessful: []types.EnableFastSnapshotRestoreErrorItem{},
			},
			expErr: nil,
		},
		{
			name:              "fail: unsuccessful response",
			snapshotID:        "snap-test-id",
			availabilityZones: []string{"us-west-2a", "invalid-zone"},
			expOutput: &ec2.EnableFastSnapshotRestoresOutput{
				Unsuccessful: []types.EnableFastSnapshotRestoreErrorItem{{
					SnapshotId: aws.String("snap-test-id"),
					FastSnapshotRestoreStateErrors: []types.EnableFastSnapshotRestoreStateErrorItem{
						{AvailabilityZone: aws.String("us-west-2a,invalid-zone"),
							Error: &types.EnableFastSnapshotRestoreStateError{
								Message: aws.String("failed to create fast snapshot restore")}},
					},
				}},
			},
			expErr: errors.New("failed to create fast snapshot restores for snapshot"),
		},
		{
			name:              "fail: error",
			snapshotID:        "",
			availabilityZones: nil,
			expOutput:         nil,
			expErr:            errors.New("EnableFastSnapshotRestores error"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			mockEC2.EXPECT().EnableFastSnapshotRestores(testutil.AnyContext(), gomock.Eq(&ec2.EnableFastSnapshotRestoresInput{
				AvailabilityZones: tc.availabilityZones,
				SourceSnapshotIds: []string{tc.snapshotID},
			}), testutil.EC2Options()).Return(tc.expOutput, tc.expErr).MinTimes(1)

			response, err := c.EnableFastSnapshotRestores(ctx, tc.availabilityZones, tc.snapshotID)

			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected no error, got: %v", err)
				}
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected error %v, got %v", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected error %v, got nothing", tc.expErr)
				}
				if len(response.Successful) == 0 || len(response.Unsuccessful) > 0 {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected successful response, got %v", response)
				}
				if *response.Successful[0].SnapshotId != tc.snapshotID {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected successful response to have SnapshotId %s, got %s", tc.snapshotID, *response.Successful[0].SnapshotId)
				}
				az := strings.Split(*response.Successful[0].AvailabilityZone, ",")
				if !reflect.DeepEqual(az, tc.availabilityZones) {
					t.Fatalf("EnableFastSnapshotRestores() failed: expected successful response to have AvailabilityZone %v, got %v", az, tc.availabilityZones)
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestAvailabilityZones(t *testing.T) {
	testCases := []struct {
		name             string
		availabilityZone string
		expOutput        *ec2.DescribeAvailabilityZonesOutput
		expErr           error
	}{
		{
			name:             "success: normal",
			availabilityZone: expZone,
			expOutput: &ec2.DescribeAvailabilityZonesOutput{
				AvailabilityZones: []types.AvailabilityZone{
					{ZoneName: aws.String(expZone)},
				}},
			expErr: nil,
		},
		{
			name:             "fail: error",
			availabilityZone: "",
			expOutput:        nil,
			expErr:           errors.New("TestAvailabilityZones error"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeAvailabilityZonesInput{})).Return(tc.expOutput, tc.expErr).MinTimes(1)

			az, err := c.AvailabilityZones(ctx)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("AvailabilityZones() failed: expected no error, got: %v", err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatalf("AvailabilityZones() failed: expected error, got nothing")
				}
				if val, ok := az[tc.availabilityZone]; !ok {
					t.Fatalf("AvailabilityZones() failed: expected to find %s, got %v", tc.availabilityZone, val)
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestDeleteSnapshot(t *testing.T) {
	testCases := []struct {
		name         string
		snapshotName string
		expErr       error
	}{
		{
			name:         "success: normal",
			snapshotName: "snap-test-name",
			expErr:       nil,
		},
		{
			name:         "fail: delete snapshot return generic error",
			snapshotName: "snap-test-name",
			expErr:       errors.New("DeleteSnapshot generic error"),
		},
		{
			name:         "fail: delete snapshot return not found error",
			snapshotName: "snap-test-name",
			expErr: &smithy.GenericAPIError{
				Code:    "InvalidSnapshot.NotFound",
				Message: "",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			mockEC2.EXPECT().DeleteSnapshot(testutil.AnyContext(), gomock.Eq(&ec2.DeleteSnapshotInput{
				SnapshotId: aws.String(tc.snapshotName),
				DryRun:     aws.Bool(false),
			}), testutil.EC2Options()).Return(&ec2.DeleteSnapshotOutput{}, tc.expErr)

			_, err := c.DeleteSnapshot(ctx, tc.snapshotName)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("DeleteSnapshot() failed: expected no error, got: %v", err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("DeleteSnapshot() failed: expected error, got nothing")
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestResizeOrModifyDisk(t *testing.T) {
	testCases := []struct {
		name                 string
		volumeID             string
		existingVolume       *types.Volume
		existingVolumeError  error
		modifiedVolume       *ec2.ModifyVolumeOutput
		modifiedVolumeError  error
		expModifyVolumeInput *ec2.ModifyVolumeInput
		descModVolume        *ec2.DescribeVolumesModificationsOutput
		reqSizeGiB           int32
		modifyDiskOptions    *ModifyDiskOptions
		expErr               error
		shouldCallDescribe   bool
	}{
		{
			name:     "success: normal resize",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				Size:             aws.Int32(1),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(2),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			reqSizeGiB:         2,
			modifyDiskOptions:  &ModifyDiskOptions{},
			expErr:             nil,
			shouldCallDescribe: true,
		},
		{
			name:     "success: normal modifying state",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				Size:             aws.Int32(1),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(2),
					ModificationState: types.VolumeModificationStateModifying,
				},
			},
			descModVolume: &ec2.DescribeVolumesModificationsOutput{
				VolumesModifications: []types.VolumeModification{
					{
						VolumeId:          aws.String("vol-test"),
						TargetSize:        aws.Int32(2),
						ModificationState: types.VolumeModificationStateCompleted,
					},
				},
			},
			reqSizeGiB:         2,
			modifyDiskOptions:  &ModifyDiskOptions{},
			expErr:             nil,
			shouldCallDescribe: true,
		},
		{
			name:     "success: with previous expansion",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				Size:             aws.Int32(2),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
			},
			descModVolume: &ec2.DescribeVolumesModificationsOutput{
				VolumesModifications: []types.VolumeModification{
					{
						VolumeId:          aws.String("vol-test"),
						TargetSize:        aws.Int32(2),
						ModificationState: types.VolumeModificationStateCompleted,
					},
				},
			},
			reqSizeGiB:         2,
			modifyDiskOptions:  &ModifyDiskOptions{},
			expErr:             nil,
			shouldCallDescribe: true,
		},
		{
			name:     "success: modify IOPS, throughput and volume type",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:   aws.String("vol-test"),
				VolumeType: types.VolumeTypeGp2,
				Size:       aws.Int32(1),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP3",
				IOPS:       3000,
				Throughput: 1000,
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetVolumeType:  types.VolumeTypeGp3,
					TargetIops:        aws.Int32(3000),
					TargetThroughput:  aws.Int32(1000),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			reqSizeGiB:         1,
			expErr:             nil,
			shouldCallDescribe: true,
		},
		{
			name:     "success: modify volume type to gp3a",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
				Size:             aws.Int32(1),
				Iops:             aws.Int32(3000),
				Throughput:       aws.Int32(125),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: VolumeTypeGP3A,
				IOPS:       1000,
				Throughput: 125,
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(1),
					TargetVolumeType:  types.VolumeType(VolumeTypeGP3A),
					TargetIops:        aws.Int32(1000),
					TargetThroughput:  aws.Int32(125),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			expModifyVolumeInput: &ec2.ModifyVolumeInput{
				VolumeId:   aws.String("vol-test"),
				Size:       aws.Int32(1),
				VolumeType: types.VolumeType(VolumeTypeGP3A),
				Iops:       aws.Int32(1000),
				Throughput: aws.Int32(125),
			},
			reqSizeGiB:         1,
			shouldCallDescribe: true,
		},
		{
			name:     "success: modify volume type to io2a",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
				Size:             aws.Int32(4),
				Iops:             aws.Int32(3000),
				Throughput:       aws.Int32(125),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: VolumeTypeIO2A,
				IOPS:       100,
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(4),
					TargetVolumeType:  types.VolumeType(VolumeTypeIO2A),
					TargetIops:        aws.Int32(100),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			expModifyVolumeInput: &ec2.ModifyVolumeInput{
				VolumeId:   aws.String("vol-test"),
				Size:       aws.Int32(4),
				VolumeType: types.VolumeType(VolumeTypeIO2A),
				Iops:       aws.Int32(100),
			},
			reqSizeGiB:         4,
			shouldCallDescribe: true,
		},
		{
			name:     "success: modify size, IOPS, throughput and volume type",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				Size:             aws.Int32(1),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp2,
				Iops:             aws.Int32(2000),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP3",
				IOPS:       3000,
				Throughput: 1000,
			},
			reqSizeGiB: 2,
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(2),
					TargetVolumeType:  types.VolumeTypeGp3,
					TargetIops:        aws.Int32(3000),
					TargetThroughput:  aws.Int32(1000),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			expErr:             nil,
			shouldCallDescribe: true,
		},
		{
			name:     "success: modify TrimOnAttach",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
				Size:             aws.Int32(1),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				TrimOnAttach: string(types.TrimOnAttachEnabled),
			},
			modifiedVolume: &ec2.ModifyVolumeOutput{
				VolumeModification: &types.VolumeModification{
					VolumeId:          aws.String("vol-test"),
					TargetSize:        aws.Int32(1),
					ModificationState: types.VolumeModificationStateCompleted,
				},
			},
			expModifyVolumeInput: &ec2.ModifyVolumeInput{
				VolumeId:     aws.String("vol-test"),
				Size:         aws.Int32(1),
				TrimOnAttach: types.TrimOnAttachEnabled,
			},
			reqSizeGiB:         1,
			shouldCallDescribe: true,
		},
		{
			name:                "fail: volume doesn't exist",
			volumeID:            "vol-test",
			existingVolume:      &types.Volume{},
			existingVolumeError: errors.New("DescribeVolumes generic error"),
			reqSizeGiB:          2,
			expErr:              errors.New("ResizeDisk generic error"),
		},
		{
			name:     "failure: volume in modifying state",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				Size:             aws.Int32(1),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
			},
			descModVolume: &ec2.DescribeVolumesModificationsOutput{
				VolumesModifications: []types.VolumeModification{
					{
						VolumeId:          aws.String("vol-test"),
						TargetSize:        aws.Int32(2),
						ModificationState: types.VolumeModificationStateModifying,
					},
				},
			},
			reqSizeGiB: 2,
			expErr:     errors.New("ResizeDisk generic error"),
		},
		{
			name:     "failure: ModifyVolume returned generic error",
			volumeID: "vol-test",
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP2",
				IOPS:       3000,
			},
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp2,
				Size:             aws.Int32(1),
			},
			modifiedVolumeError: errors.New("GenericErr"),
			expErr:              errors.New("GenericErr"),
		},
		{
			name:     "failure: returned ErrInvalidArgument when ModifyVolume returned InvalidParameterCombination",
			volumeID: "vol-test",
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP2",
				IOPS:       3000,
			},
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp2,
				Size:             aws.Int32(1),
			},
			modifiedVolumeError: errors.New("InvalidParameterCombination: The parameter iops is not supported for gp2 volumes"),
			expErr:              errors.New("InvalidParameterCombination: The parameter iops is not supported for gp2 volumes"),
		},
		{
			name:     "failure: returned ErrInvalidArgument when ModifyVolume returned UnknownVolumeType",
			volumeID: "vol-test",
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GPFake",
			},
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp2,
				Size:             aws.Int32(1),
			},
			modifiedVolumeError: errors.New("UnknownVolumeType: Unknown volume type: GPFake"),
			expErr:              errors.New("UnknownVolumeType: Unknown volume type: GPFake"),
		},
		{
			name:     "failure: returned ErrInvalidArgument when ModifyVolume returned InvalidParameterValue",
			volumeID: "vol-test",
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP3",
				IOPS:       9999999,
			},
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp2,
				Size:             aws.Int32(1),
			},
			modifiedVolumeError: errors.New("InvalidParameterValue: iops value 9999999 is not valid"),
			expErr:              errors.New("InvalidParameterValue: iops value 9999999 is not valid"),
		},
		{
			name:     "success: does not call ModifyVolume when no modification required",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				VolumeType:       types.VolumeTypeGp3,
				Iops:             aws.Int32(3000),
				Size:             aws.Int32(1),
			},
			modifyDiskOptions: &ModifyDiskOptions{
				VolumeType: "GP3",
				IOPS:       3000,
			},
			shouldCallDescribe: true,
			reqSizeGiB:         1,
		},
		{
			name:     "success: does not call ModifyVolume when no modification required (with size)",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				Size:             aws.Int32(13),
				Iops:             aws.Int32(3000),
				VolumeType:       types.VolumeTypeGp3,
			},
			reqSizeGiB: 13,
			modifyDiskOptions: &ModifyDiskOptions{
				IOPS: 3000,
			},
			shouldCallDescribe: true,
		},
		{
			name:     "success: does not call ModifyVolume when TrimOnAttach already matches",
			volumeID: "vol-test",
			existingVolume: &types.Volume{
				VolumeId:         aws.String("vol-test"),
				AvailabilityZone: aws.String(defaultZone),
				Size:             aws.Int32(1),
				VolumeType:       types.VolumeTypeGp3,
				TrimOnAttach:     types.TrimOnAttachEnabled,
			},
			modifyDiskOptions: &ModifyDiskOptions{
				TrimOnAttach: string(types.TrimOnAttachEnabled),
			},
			shouldCallDescribe: true,
			reqSizeGiB:         1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			if tc.existingVolume != nil || tc.existingVolumeError != nil {
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(
					&ec2.DescribeVolumesOutput{
						Volumes: []types.Volume{
							*tc.existingVolume,
						},
					}, tc.existingVolumeError)

				if tc.shouldCallDescribe {
					newVolume := tc.existingVolume
					if tc.reqSizeGiB != 0 {
						newVolume.Size = aws.Int32(tc.reqSizeGiB)
					}
					if tc.modifyDiskOptions != nil {
						if tc.modifyDiskOptions.IOPS != 0 {
							newVolume.Iops = aws.Int32(tc.modifyDiskOptions.IOPS)
						}
						if tc.modifyDiskOptions.Throughput != 0 {
							newVolume.Throughput = aws.Int32(tc.modifyDiskOptions.Throughput)
						}
						if tc.modifyDiskOptions.VolumeType != "" {
							newVolume.VolumeType = types.VolumeType(tc.modifyDiskOptions.VolumeType)
						}
						if tc.modifyDiskOptions.TrimOnAttach != "" {
							newVolume.TrimOnAttach = types.TrimOnAttach(tc.modifyDiskOptions.TrimOnAttach)
						}
					}
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(
						&ec2.DescribeVolumesOutput{
							Volumes: []types.Volume{
								*newVolume,
							},
						}, tc.existingVolumeError)
				}
			}

			mockEC2.EXPECT().DescribeTags(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeTagsInput{})).Return(&ec2.DescribeTagsOutput{}, nil).AnyTimes()

			// Mock CreateVolume for getVolumeLimits dry-run calls
			mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{Code: "DryRunOperation"}).AnyTimes()

			if tc.modifiedVolume != nil || tc.modifiedVolumeError != nil {
				modifyVolumeCall := mockEC2.EXPECT().ModifyVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.ModifyVolumeInput{}), testutil.EC2Options())
				if tc.expModifyVolumeInput != nil {
					modifyVolumeCall.DoAndReturn(func(_ context.Context, input *ec2.ModifyVolumeInput, _ ...func(*ec2.Options)) (*ec2.ModifyVolumeOutput, error) {
						assert.Equal(t, tc.expModifyVolumeInput, input)
						return tc.modifiedVolume, tc.modifiedVolumeError
					}).MinTimes(1)
				} else {
					modifyVolumeCall.Return(tc.modifiedVolume, tc.modifiedVolumeError).MinTimes(1)
				}
			}
			if tc.descModVolume != nil {
				mockEC2.EXPECT().DescribeVolumesModifications(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesModificationsInput{}), testutil.EC2Options()).Return(tc.descModVolume, nil).MinTimes(1)
			} else {
				emptyOutput := &ec2.DescribeVolumesModificationsOutput{}
				mockEC2.EXPECT().DescribeVolumesModifications(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesModificationsInput{}), testutil.EC2Options()).Return(emptyOutput, nil).AnyTimes()
			}

			newSize, err := c.ResizeOrModifyDisk(ctx, tc.volumeID, util.GiBToBytes(tc.reqSizeGiB), tc.modifyDiskOptions)
			switch {
			case errors.Is(tc.expErr, ErrInvalidArgument):
				require.ErrorIs(t, err, ErrInvalidArgument, "ResizeOrModifyDisk() should return ErrInvalidArgument")
			case tc.expErr != nil:
				require.Error(t, err, "ResizeOrModifyDisk() should return error")
			default:
				require.NoError(t, err, "ResizeOrModifyDisk() should not return error")
				assert.Equal(t, tc.reqSizeGiB, newSize, "ResizeOrModifyDisk() returned unexpected capacity")
			}

			mockCtrl.Finish()
		})
	}
}

func TestResizeOrModifyDiskMultiAZIOPSProbe(t *testing.T) {
	const volumeID = "vol-test"

	volume := types.Volume{
		VolumeId:           aws.String(volumeID),
		Size:               aws.Int32(10),
		AvailabilityZone:   aws.String("us-east-1c"),
		AvailabilityZoneId: aws.String("use1-az4"),
		VolumeType:         types.VolumeTypeGp3,
		Iops:               aws.Int32(3000),
		MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
			ConfigurationType: types.MultiAzConfigurationTypeMultiAz1,
			StandbyAvailabilityZones: []types.StandbyVolumeAvailabilityZone{
				{
					AvailabilityZone:   aws.String("us-east-1d"),
					AvailabilityZoneId: aws.String("use1-az6"),
				},
			},
		},
	}
	modifiedVolume := volume
	modifiedVolume.Iops = aws.Int32(4000)

	mockEC2 := NewMockEC2API(gomock.NewController(t))
	describeCalls := 0
	mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).DoAndReturn(
		func(context.Context, *ec2.DescribeVolumesInput, ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
			describeCalls++
			if describeCalls == 1 {
				return &ec2.DescribeVolumesOutput{Volumes: []types.Volume{volume}}, nil
			}
			return &ec2.DescribeVolumesOutput{Volumes: []types.Volume{modifiedVolume}}, nil
		},
	).Times(2)
	mockEC2.EXPECT().DescribeVolumesModifications(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesModificationsInput{}), testutil.EC2Options()).Return(
		&ec2.DescribeVolumesModificationsOutput{},
		nil,
	).Times(2)
	mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
		func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
			require.NotNil(t, input.MultiAvailabilityZoneConfiguration)
			assert.Equal(t, types.MultiAzConfigurationTypeMultiAz1, input.MultiAvailabilityZoneConfiguration.ConfigurationType)
			require.Len(t, input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones, 1)
			assert.Equal(t, "us-east-1d", aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZone))
			assert.Nil(t, input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZoneId)
			return nil, &smithy.GenericAPIError{Code: "DryRunOperation"}
		},
	)
	mockEC2.EXPECT().ModifyVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.ModifyVolumeInput{}), testutil.EC2Options()).Return(
		&ec2.ModifyVolumeOutput{
			VolumeModification: &types.VolumeModification{
				VolumeId:          aws.String(volumeID),
				TargetIops:        aws.Int32(4000),
				ModificationState: types.VolumeModificationStateCompleted,
			},
		},
		nil,
	)

	c := newCloud(mockEC2)
	size, err := c.ResizeOrModifyDisk(t.Context(), volumeID, util.GiBToBytes(10), &ModifyDiskOptions{IOPS: 4000})
	require.NoError(t, err)
	assert.Equal(t, int32(10), size)
}

func TestModifyTags(t *testing.T) {
	validTagsToAddInput := map[string]string{
		"key1": "value1",
		"key2": "value2",
		"key3": "",
	}

	validTagsToDeleteInput := []string{
		"key1",
		"key2",
	}

	emptyTagsToAddInput := map[string]string{}
	emptyTagsToDeleteInput := []string{}

	testCases := []struct {
		name              string
		volumeID          string
		negativeCase      bool
		modifyTagsOptions ModifyTagsOptions
		expErr            error
	}{
		{
			name:     "success normal tag addition",
			volumeID: "mod-tag-test-name",
			modifyTagsOptions: ModifyTagsOptions{
				TagsToAdd: validTagsToAddInput,
			},
			expErr: nil,
		},
		{
			name:     "success normal tag deletion",
			volumeID: "mod-tag-test-name",
			modifyTagsOptions: ModifyTagsOptions{
				TagsToDelete: validTagsToDeleteInput,
			},
			expErr: nil,
		},
		{
			name:     "success normal tag addition and tag deletion",
			volumeID: "mod-tag-test-name",
			modifyTagsOptions: ModifyTagsOptions{
				TagsToAdd:    validTagsToAddInput,
				TagsToDelete: validTagsToDeleteInput,
			},
			expErr: nil,
		},
		{
			name:         "fail: EC2 API generic error TagsToAdd",
			volumeID:     "mod-tag-test-name",
			negativeCase: true,
			expErr:       errors.New("Generic EC2 API error"),
			modifyTagsOptions: ModifyTagsOptions{
				TagsToAdd:    validTagsToAddInput,
				TagsToDelete: emptyTagsToDeleteInput,
			},
		},
		{
			name:         "fail: EC2 API generic error TagsToDelete",
			volumeID:     "mod-tag-test-name",
			negativeCase: true,
			expErr:       errors.New("Generic EC2 API error"),
			modifyTagsOptions: ModifyTagsOptions{
				TagsToAdd:    emptyTagsToAddInput,
				TagsToDelete: validTagsToDeleteInput,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()

			if len(tc.modifyTagsOptions.TagsToAdd) > 0 {
				if tc.negativeCase {
					mockEC2.EXPECT().CreateTags(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateTagsInput{})).Return(nil, tc.expErr).Times(1)
				} else {
					mockEC2.EXPECT().CreateTags(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateTagsInput{})).Return(&ec2.CreateTagsOutput{}, tc.expErr).Times(1)
				}
			}
			if len(tc.modifyTagsOptions.TagsToDelete) > 0 {
				if tc.negativeCase {
					mockEC2.EXPECT().DeleteTags(testutil.AnyContext(), testutil.EC2Input(&ec2.DeleteTagsInput{})).Return(nil, tc.expErr).Times(1)
				} else {
					mockEC2.EXPECT().DeleteTags(testutil.AnyContext(), testutil.EC2Input(&ec2.DeleteTagsInput{})).Return(&ec2.DeleteTagsOutput{}, tc.expErr).Times(1)
				}
			}

			err := c.ModifyTags(ctx, tc.volumeID, tc.modifyTagsOptions)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("ModifyTags() failed: expected no error, got: %v", err)
				} else if !strings.Contains(err.Error(), tc.expErr.Error()) {
					t.Fatalf("ModifyTags() failed: expected error %v, got: %v", tc.expErr, err)
				}
			} else if tc.expErr != nil {
				t.Fatal("ModifyTags() failed: expected error, got nothing")
			}

			mockCtrl.Finish()
		})
	}
}

func TestGetSnapshotByName(t *testing.T) {
	testCases := []struct {
		name            string
		snapshotName    string
		snapshotOptions *SnapshotOptions
		expSnapshot     *Snapshot
		expErr          error
	}{
		{
			name:         "success: normal",
			snapshotName: "snap-test-name",
			snapshotOptions: &SnapshotOptions{
				Tags: map[string]string{
					SnapshotNameTagKey: "snap-test-name",
					AwsEbsDriverTagKey: "true",
					"extra-tag-key":    "extra-tag-value",
				},
			},
			expSnapshot: &Snapshot{
				SnapshotID:     "snap-test-id",
				SourceVolumeID: "snap-test-volume",
				Size:           10,
				CreationTime:   time.Now(),
				ReadyToUse:     true,
			},
			expErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ec2snapshot := types.Snapshot{
				SnapshotId: aws.String(tc.expSnapshot.SnapshotID),
				VolumeId:   aws.String(tc.expSnapshot.SourceVolumeID),
				VolumeSize: aws.Int32(tc.expSnapshot.Size),
				StartTime:  aws.Time(tc.expSnapshot.CreationTime),
				State:      types.SnapshotStateCompleted,
				Tags: []types.Tag{
					{
						Key:   aws.String(SnapshotNameTagKey),
						Value: aws.String(tc.snapshotName),
					},
					{
						Key:   aws.String(AwsEbsDriverTagKey),
						Value: aws.String("true"),
					},
					{
						Key:   aws.String("extra-tag-key"),
						Value: aws.String("extra-tag-value"),
					},
				},
			}

			ctx := t.Context()

			mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{Snapshots: []types.Snapshot{ec2snapshot}}, nil)

			snapshot, err := c.GetSnapshotByName(ctx, tc.snapshotName)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("GetSnapshotByName() failed: expected no error, got: %v", err)
				}
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("GetSnapshotByName() failed: expected error %q, got %q", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("GetSnapshotByName() failed: expected error, got nothing")
				}
				if snapshot.SnapshotID != tc.expSnapshot.SnapshotID {
					t.Fatalf("GetSnapshotByName() failed: expected snapshot ID %q, got %q", tc.expSnapshot.SnapshotID, snapshot.SnapshotID)
				}
				if snapshot.SourceVolumeID != tc.expSnapshot.SourceVolumeID {
					t.Fatalf("GetSnapshotByName() failed: expected source volume ID %q, got %q", tc.expSnapshot.SourceVolumeID, snapshot.SourceVolumeID)
				}
				if snapshot.Size != tc.expSnapshot.Size {
					t.Fatalf("GetSnapshotByName() failed: expected size %d, got %d", tc.expSnapshot.Size, snapshot.Size)
				}
				if !snapshot.CreationTime.Equal(tc.expSnapshot.CreationTime) {
					t.Fatalf("GetSnapshotByName() failed: expected creation time %v, got %v", tc.expSnapshot.CreationTime, snapshot.CreationTime)
				}
				if snapshot.ReadyToUse != tc.expSnapshot.ReadyToUse {
					t.Fatalf("GetSnapshotByName() failed: expected ready to use %t, got %t", tc.expSnapshot.ReadyToUse, snapshot.ReadyToUse)
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestGetSnapshotByID(t *testing.T) {
	testCases := []struct {
		name        string
		snapshotID  string
		expSnapshot *Snapshot
		expErr      error
	}{
		{
			name:       "success: normal",
			snapshotID: "snap-test-name",
			expSnapshot: &Snapshot{
				SnapshotID:     "snap-test-name",
				SourceVolumeID: "snap-test-volume",
				Size:           10,
				CreationTime:   time.Now(),
				ReadyToUse:     true,
			},
			expErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ec2snapshot := types.Snapshot{
				SnapshotId: aws.String(tc.snapshotID),
				VolumeId:   aws.String(tc.expSnapshot.SourceVolumeID),
				VolumeSize: aws.Int32(tc.expSnapshot.Size),
				StartTime:  aws.Time(tc.expSnapshot.CreationTime),
				State:      types.SnapshotStateCompleted,
			}

			ctx := t.Context()

			mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{Snapshots: []types.Snapshot{ec2snapshot}}, nil)

			snapshot, err := c.GetSnapshotByID(ctx, tc.snapshotID)
			if err != nil {
				if tc.expErr == nil {
					t.Fatalf("GetSnapshotByID() failed: expected no error, got: %v", err)
				}
				if err.Error() != tc.expErr.Error() {
					t.Fatalf("GetSnapshotByID() failed: expected error %q, got %q", tc.expErr, err)
				}
			} else {
				if tc.expErr != nil {
					t.Fatal("GetSnapshotByID() failed: expected error, got nothing")
				}
				if snapshot.SnapshotID != tc.expSnapshot.SnapshotID {
					t.Fatalf("GetSnapshotByID() failed: expected snapshot ID %q, got %q", tc.expSnapshot.SnapshotID, snapshot.SnapshotID)
				}
				if snapshot.SourceVolumeID != tc.expSnapshot.SourceVolumeID {
					t.Fatalf("GetSnapshotByID() failed: expected source volume ID %q, got %q", tc.expSnapshot.SourceVolumeID, snapshot.SourceVolumeID)
				}
				if snapshot.Size != tc.expSnapshot.Size {
					t.Fatalf("GetSnapshotByID() failed: expected size %d, got %d", tc.expSnapshot.Size, snapshot.Size)
				}
				if !snapshot.CreationTime.Equal(tc.expSnapshot.CreationTime) {
					t.Fatalf("GetSnapshotByID() failed: expected creation time %v, got %v", tc.expSnapshot.CreationTime, snapshot.CreationTime)
				}
				if snapshot.ReadyToUse != tc.expSnapshot.ReadyToUse {
					t.Fatalf("GetSnapshotByID() failed: expected ready to use %t, got %t", tc.expSnapshot.ReadyToUse, snapshot.ReadyToUse)
				}
			}

			mockCtrl.Finish()
		})
	}
}
func TestListSnapshots(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success: normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				expSnapshots := []*Snapshot{
					{
						SourceVolumeID: "snap-test-volume1",
						SnapshotID:     "snap-test-name1",
						Size:           10,
						CreationTime:   time.Now(),
						ReadyToUse:     true,
					},
					{
						SourceVolumeID: "snap-test-volume2",
						SnapshotID:     "snap-test-name2",
						Size:           20,
						CreationTime:   time.Now(),
						ReadyToUse:     true,
					},
				}
				ec2Snapshots := []types.Snapshot{
					{
						SnapshotId: aws.String(expSnapshots[0].SnapshotID),
						VolumeId:   aws.String(expSnapshots[0].SourceVolumeID),
						VolumeSize: aws.Int32(expSnapshots[0].Size),
						StartTime:  aws.Time(expSnapshots[0].CreationTime),
						State:      types.SnapshotStateCompleted,
					},
					{
						SnapshotId: aws.String(expSnapshots[1].SnapshotID),
						VolumeId:   aws.String(expSnapshots[1].SourceVolumeID),
						VolumeSize: aws.Int32(expSnapshots[1].Size),
						StartTime:  aws.Time(expSnapshots[1].CreationTime),
						State:      types.SnapshotStateCompleted,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockEC2 := NewMockEC2API(mockCtl)
				c := newCloud(mockEC2)

				ctx := t.Context()

				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{Snapshots: ec2Snapshots}, nil)

				resp, err := c.ListSnapshots(ctx, "", 0, "")
				if err != nil {
					t.Fatalf("ListSnapshots() failed: expected no error, got: %v", err)
				}

				if len(resp.Snapshots) != len(expSnapshots) {
					t.Fatalf("Expected %d snapshots, got %d", len(expSnapshots), len(resp.Snapshots))
				}

				for i, snap := range resp.Snapshots {
					if snap.SourceVolumeID != expSnapshots[i].SourceVolumeID {
						t.Fatalf("Unexpected source volume. Expected %s, got %s", expSnapshots[i].SourceVolumeID, snap.SourceVolumeID)
					}
					if snap.SnapshotID != expSnapshots[i].SnapshotID {
						t.Fatalf("Unexpected snapshot ID. Expected %s, got %s", expSnapshots[i].SnapshotID, snap.SnapshotID)
					}
					if snap.Size != expSnapshots[i].Size {
						t.Fatalf("Unexpected snapshot size. Expected %d, got %d", expSnapshots[i].Size, snap.Size)
					}
					if !snap.CreationTime.Equal(expSnapshots[i].CreationTime) {
						t.Fatalf("Unexpected creation time. Expected %v, got %v", expSnapshots[i].CreationTime, snap.CreationTime)
					}
					if snap.ReadyToUse != expSnapshots[i].ReadyToUse {
						t.Fatalf("Unexpected ready to use state. Expected %t, got %t", expSnapshots[i].ReadyToUse, snap.ReadyToUse)
					}
				}
			},
		},
		{
			name: "success: with volume ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				sourceVolumeID := "snap-test-volume"
				expSnapshots := []*Snapshot{
					{
						SourceVolumeID: sourceVolumeID,
						SnapshotID:     "snap-test-name1",
						Size:           10,
						CreationTime:   time.Now(),
						ReadyToUse:     true,
					},
					{
						SourceVolumeID: sourceVolumeID,
						SnapshotID:     "snap-test-name2",
						Size:           20,
						CreationTime:   time.Now(),
						ReadyToUse:     true,
					},
				}
				ec2Snapshots := []types.Snapshot{
					{
						SnapshotId: aws.String(expSnapshots[0].SnapshotID),
						VolumeId:   aws.String(sourceVolumeID),
						VolumeSize: aws.Int32(expSnapshots[0].Size),
						StartTime:  aws.Time(expSnapshots[0].CreationTime),
						State:      types.SnapshotStateCompleted,
					},
					{
						SnapshotId: aws.String(expSnapshots[1].SnapshotID),
						VolumeId:   aws.String(sourceVolumeID),
						VolumeSize: aws.Int32(expSnapshots[1].Size),
						StartTime:  aws.Time(expSnapshots[1].CreationTime),
						State:      types.SnapshotStateCompleted,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockEC2 := NewMockEC2API(mockCtl)
				c := newCloud(mockEC2)

				ctx := t.Context()

				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{Snapshots: ec2Snapshots}, nil)

				resp, err := c.ListSnapshots(ctx, sourceVolumeID, 0, "")
				if err != nil {
					t.Fatalf("ListSnapshots() failed: expected no error, got: %v", err)
				}

				if len(resp.Snapshots) != len(expSnapshots) {
					t.Fatalf("Expected %d snapshots, got %d", len(expSnapshots), len(resp.Snapshots))
				}

				for i, snap := range resp.Snapshots {
					if snap.SourceVolumeID != expSnapshots[i].SourceVolumeID {
						t.Fatalf("Unexpected source volume. Expected %s, got %s", expSnapshots[i].SourceVolumeID, snap.SourceVolumeID)
					}
					if snap.SnapshotID != expSnapshots[i].SnapshotID {
						t.Fatalf("Unexpected snapshot ID. Expected %s, got %s", expSnapshots[i].SnapshotID, snap.SnapshotID)
					}
					if snap.Size != expSnapshots[i].Size {
						t.Fatalf("Unexpected snapshot size. Expected %d, got %d", expSnapshots[i].Size, snap.Size)
					}
					if !snap.CreationTime.Equal(expSnapshots[i].CreationTime) {
						t.Fatalf("Unexpected creation time. Expected %v, got %v", expSnapshots[i].CreationTime, snap.CreationTime)
					}
					if snap.ReadyToUse != expSnapshots[i].ReadyToUse {
						t.Fatalf("Unexpected ready to use state. Expected %t, got %t", expSnapshots[i].ReadyToUse, snap.ReadyToUse)
					}
				}
			},
		},
		{
			name: "success: max results, next token",
			testFunc: func(t *testing.T) {
				t.Helper()
				maxResults := 5
				nextTokenValue := "nextTokenValue"
				var expSnapshots []*Snapshot
				for i := range maxResults * 2 {
					expSnapshots = append(expSnapshots, &Snapshot{
						SourceVolumeID: "snap-test-volume1",
						SnapshotID:     fmt.Sprintf("snap-test-name%d", i),
						CreationTime:   time.Now(),
						ReadyToUse:     true,
					})
				}

				var ec2Snapshots []types.Snapshot
				for i := range maxResults * 2 {
					ec2Snapshots = append(ec2Snapshots, types.Snapshot{
						SnapshotId: aws.String(expSnapshots[i].SnapshotID),
						VolumeId:   aws.String(fmt.Sprintf("snap-test-volume%d", i)),
						VolumeSize: aws.Int32(expSnapshots[i].Size),
						StartTime:  aws.Time(expSnapshots[i].CreationTime),
						State:      types.SnapshotStateCompleted,
					})
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockEC2 := NewMockEC2API(mockCtl)
				c := newCloud(mockEC2)

				ctx := t.Context()

				firstCall := mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{
					Snapshots: ec2Snapshots[:maxResults],
					NextToken: aws.String(nextTokenValue),
				}, nil)
				secondCall := mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{
					Snapshots: ec2Snapshots[maxResults:],
				}, nil)
				gomock.InOrder(
					firstCall,
					secondCall,
				)

				firstSnapshotsResponse, err := c.ListSnapshots(ctx, "", 5, "")
				if err != nil {
					t.Fatalf("ListSnapshots() failed: expected no error, got: %v", err)
				}

				if len(firstSnapshotsResponse.Snapshots) != maxResults {
					t.Fatalf("Expected %d snapshots, got %d", maxResults, len(firstSnapshotsResponse.Snapshots))
				}

				if firstSnapshotsResponse.NextToken != nextTokenValue {
					t.Fatalf("Expected next token value '%s' got '%s'", nextTokenValue, firstSnapshotsResponse.NextToken)
				}

				secondSnapshotsResponse, err := c.ListSnapshots(ctx, "", 0, firstSnapshotsResponse.NextToken)
				if err != nil {
					t.Fatalf("CreateSnapshot() failed: expected no error, got: %v", err)
				}

				if len(secondSnapshotsResponse.Snapshots) != maxResults {
					t.Fatalf("Expected %d snapshots, got %d", maxResults, len(secondSnapshotsResponse.Snapshots))
				}

				if secondSnapshotsResponse.NextToken != "" {
					t.Fatalf("Expected next token value to be empty got %s", secondSnapshotsResponse.NextToken)
				}
			},
		},
		{
			name: "fail: AWS DescribeSnapshots error",
			testFunc: func(t *testing.T) {
				t.Helper()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockEC2 := NewMockEC2API(mockCtl)
				c := newCloud(mockEC2)

				ctx := t.Context()

				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(nil, errors.New("test error"))

				if _, err := c.ListSnapshots(ctx, "", 0, ""); err == nil {
					t.Fatalf("ListSnapshots() failed: expected an error, got none")
				}
			},
		},
		{
			name: "fail: no snapshots ErrNotFound",
			testFunc: func(t *testing.T) {
				t.Helper()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockEC2 := NewMockEC2API(mockCtl)
				c := newCloud(mockEC2)

				ctx := t.Context()

				mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeSnapshotsInput{})).Return(&ec2.DescribeSnapshotsOutput{}, nil)

				_, err := c.ListSnapshots(ctx, "", 0, "")
				if err != nil {
					if !errors.Is(err, ErrNotFound) {
						t.Fatalf("Expected error %v, got %v", ErrNotFound, err)
					}
				} else {
					t.Fatalf("Expected error, got none")
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestWaitForAttachmentState(t *testing.T) {
	testCases := []struct {
		name               string
		volumeID           string
		expectedState      types.VolumeAttachmentState
		expectedInstance   string
		expectedDevice     string
		alreadyAssigned    bool
		expectError        bool
		associatedResource *string
		expectedCardIndex  *int32
	}{
		{
			name:             "success: attached",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      false,
		},
		{
			name:             "success: detached",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateDetached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      false,
		},
		{
			name:             "success: disk not found, assumed detached",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateDetached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      false,
		},
		{
			name:             "success: multiple attachments with Multi-Attach enabled",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      false,
		},
		{
			name:             "failure: disk not found, expected attached",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      true,
		},
		{
			name:             "failure: unexpected device",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   "/dev/xvdab",
			alreadyAssigned:  false,
			expectError:      true,
		},
		{
			name:             "failure: unexpected instance",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1235",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      true,
		},
		{
			name:             "failure: already assigned but detached state",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  true,
			expectError:      true,
		},
		{
			name:             "failure: already assigned but attaching state",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  true,
			expectError:      false,
		},
		{
			name:             "failure: multiple attachments with Multi-Attach disabled",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      true,
		},
		{
			name:               "success: HyperPod attached",
			volumeID:           "vol-test-1234",
			expectedState:      types.VolumeAttachmentStateAttached,
			expectedInstance:   "hyperpod-cluster1-i-1234567890",
			associatedResource: aws.String("arn:aws:sagemaker:us-east-1:123456789012:cluster/cluster1-i-1234567890"),
			alreadyAssigned:    false,
			expectError:        false,
		},
		{
			name:               "success: HyperPod detached",
			volumeID:           "vol-test-1234",
			expectedState:      types.VolumeAttachmentStateDetached,
			expectedInstance:   "hyperpod-cluster1-i-1234567890",
			associatedResource: aws.String("arn:aws:sagemaker:us-east-1:123456789012:cluster/cluster1-i-1234567890"),
			alreadyAssigned:    false,
			expectError:        false,
		},
		{
			name:               "failure: HyperPod with mismatch AssociatedResource",
			volumeID:           "vol-test-1234",
			expectedState:      types.VolumeAttachmentStateAttached,
			expectedInstance:   "hyperpod-cluster1-i-1234567890",
			associatedResource: aws.String("arn:aws:sagemaker:us-east-1:123456789012:cluster/cluster1-i-0987654321"),
			alreadyAssigned:    false,
			expectError:        true,
		},
		{
			name:               "failure: HyperPod with invalid instanceId in AssociatedResource",
			volumeID:           "vol-test-1234",
			expectedState:      types.VolumeAttachmentStateAttached,
			expectedInstance:   "hyperpod-cluster1-i-1234567890",
			associatedResource: aws.String("arn:aws:sagemaker:us-east-1:123456789012:cluster/cluster1-invalid-id"),
			alreadyAssigned:    false,
			expectError:        true,
		},
		{
			name:             "failure: stuck attaching triggers detach",
			volumeID:         "vol-test-1234",
			expectedState:    types.VolumeAttachmentStateAttached,
			expectedInstance: "1234",
			expectedDevice:   defaultPath,
			alreadyAssigned:  false,
			expectError:      true,
		},
		{
			name:              "success: attached with card index",
			volumeID:          "vol-test-1234",
			expectedState:     types.VolumeAttachmentStateAttached,
			expectedInstance:  "1234",
			expectedDevice:    defaultPath,
			expectedCardIndex: aws.Int32(1),
			alreadyAssigned:   false,
			expectError:       false,
		},
		{
			name:              "failure: card index mismatch",
			volumeID:          "vol-test-1234",
			expectedState:     types.VolumeAttachmentStateAttached,
			expectedInstance:  "1234",
			expectedDevice:    defaultPath,
			expectedCardIndex: aws.Int32(2),
			alreadyAssigned:   false,
			expectError:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			attachedVol := types.Volume{
				VolumeId:    aws.String(tc.volumeID),
				Attachments: []types.VolumeAttachment{{Device: aws.String(defaultPath), InstanceId: aws.String("1234"), State: types.VolumeAttachmentStateAttached}},
			}

			attachingVol := types.Volume{
				VolumeId:    aws.String(tc.volumeID),
				Attachments: []types.VolumeAttachment{{Device: aws.String(defaultPath), InstanceId: aws.String("1234"), State: types.VolumeAttachmentStateAttaching}},
			}

			detachedVol := types.Volume{
				VolumeId:    aws.String(tc.volumeID),
				Attachments: []types.VolumeAttachment{{Device: aws.String(defaultPath), InstanceId: aws.String("1234"), State: types.VolumeAttachmentStateDetached}},
			}

			multipleAttachmentsVol := types.Volume{
				VolumeId:           aws.String(tc.volumeID),
				Attachments:        []types.VolumeAttachment{{Device: aws.String(defaultPath), InstanceId: aws.String("1235"), State: types.VolumeAttachmentStateAttached}, {Device: aws.String(defaultPath), InstanceId: aws.String("1234"), State: types.VolumeAttachmentStateAttached}},
				MultiAttachEnabled: aws.Bool(false),
			}

			hyperpodAttachedVol := types.Volume{
				VolumeId:    aws.String(tc.volumeID),
				Attachments: []types.VolumeAttachment{{State: types.VolumeAttachmentStateAttached, AssociatedResource: tc.associatedResource}},
			}

			hyperpodDetachedVol := types.Volume{
				VolumeId:    aws.String(tc.volumeID),
				Attachments: []types.VolumeAttachment{{State: types.VolumeAttachmentStateDetached, AssociatedResource: tc.associatedResource}},
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			switch tc.name {
			case "success: detached":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{detachedVol}}, nil).MinTimes(1)
			case "failure: already assigned but detached state":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{detachedVol}}, nil)
				mockEC2.EXPECT().AttachVolume(testutil.AnyContext(), gomock.Eq(&ec2.AttachVolumeInput{
					Device:     aws.String(defaultPath),
					InstanceId: aws.String("1234"),
					VolumeId:   aws.String("vol-test-1234"),
				})).Return(nil, nil)
			case "failure: already assigned but attaching state":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachingVol}}, nil)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachedVol}}, nil)
			case "success: disk not found, assumed detached", "failure: disk not found, expected attached":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(nil, &smithy.GenericAPIError{
					Code:    "InvalidVolume.NotFound",
					Message: "foo",
				}).MinTimes(1)
			case "success: multiple attachments with Multi-Attach enabled":
				multipleAttachmentsVol.MultiAttachEnabled = aws.Bool(true)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{multipleAttachmentsVol}}, nil).MinTimes(1)
			case "success: HyperPod attached":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{hyperpodAttachedVol}}, nil).MinTimes(1)
			case "success: HyperPod detached":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{hyperpodDetachedVol}}, nil).MinTimes(1)
			case "failure: HyperPod with mismatch AssociatedResource":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{hyperpodAttachedVol}}, nil).MinTimes(1)
			case "failure: HyperPod with invalid instanceId in AssociatedResource":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{hyperpodAttachedVol}}, nil).MinTimes(1)
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{hyperpodAttachedVol}}, nil).AnyTimes()
			case "success: attached with card index":
				attachedVolWithCardIndex := types.Volume{
					VolumeId: aws.String(tc.volumeID),
					Attachments: []types.VolumeAttachment{{
						Device:       aws.String(defaultPath),
						InstanceId:   aws.String("1234"),
						State:        types.VolumeAttachmentStateAttached,
						EbsCardIndex: aws.Int32(1),
					}},
				}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachedVolWithCardIndex}}, nil).AnyTimes()
			case "failure: card index mismatch":
				attachedVolWithWrongCardIndex := types.Volume{
					VolumeId: aws.String(tc.volumeID),
					Attachments: []types.VolumeAttachment{{
						Device:       aws.String(defaultPath),
						InstanceId:   aws.String("1234"),
						State:        types.VolumeAttachmentStateAttached,
						EbsCardIndex: aws.Int32(1), // Different from expected (2)
					}},
				}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachedVolWithWrongCardIndex}}, nil).AnyTimes()
			case "failure: multiple attachments with Multi-Attach disabled":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{multipleAttachmentsVol}}, nil).MinTimes(1)
			case "failure: stuck attaching triggers detach":
				stuckAttachTime := time.Now().Add(-100 * time.Second)
				stuckAttachingVol := types.Volume{
					VolumeId:    aws.String(tc.volumeID),
					Attachments: []types.VolumeAttachment{{Device: aws.String(defaultPath), InstanceId: aws.String("1234"), State: types.VolumeAttachmentStateAttaching, AttachTime: &stuckAttachTime}},
				}
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{stuckAttachingVol}}, nil)
				mockEC2.EXPECT().DetachVolume(testutil.AnyContext(), gomock.Eq(&ec2.DetachVolumeInput{
					VolumeId:   aws.String("vol-test-1234"),
					InstanceId: aws.String("1234"),
				}), testutil.EC2Options()).Return(nil, nil)
			case "failure: disk still attaching":
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachingVol}}, nil).MinTimes(1)
			case "failure: context cancelled":
				mockEC2.EXPECT().DescribeVolumes(ctx, testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachingVol}}, nil).MinTimes(1)
				cancel()
			default:
				mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{attachedVol}}, nil).MinTimes(1)
			}

			attachment, err := c.WaitForAttachmentState(ctx, tc.expectedState, tc.volumeID, tc.expectedInstance, tc.expectedDevice, tc.alreadyAssigned, tc.expectedCardIndex)

			if tc.expectError {
				if err == nil {
					t.Fatal("WaitForAttachmentState() failed: expected error, got nothing")
				}
			} else {
				if err != nil {
					t.Fatalf("WaitForAttachmentState() failed: expected no error, got %v", err)
				}

				if tc.expectedState == types.VolumeAttachmentStateAttached {
					if attachment == nil {
						t.Fatal("WaiForAttachmentState() failed: expected attachment, got nothing")
					}
				} else {
					if attachment != nil {
						t.Fatalf("WaiForAttachmentState() failed: expected no attachment, got %v", attachment)
					}
				}
			}
		})
	}
}

type testVolumeStatusBatcher struct {
	delay time.Duration
	ec2   util.EC2API
}

func newTestVolumeStatusBatcher(delay time.Duration, ec2Client util.EC2API) volumeStatusBatcher {
	return &testVolumeStatusBatcher{
		delay: delay,
		ec2:   ec2Client,
	}
}

func (b *testVolumeStatusBatcher) AddTask(volumeID string, resultChan chan batcher.BatchResult[*types.VolumeStatusItem]) {
	go func() {
		synctest.Sleep(b.delay)
		results, err := execBatchDescribeVolumeStatus(b.ec2, []string{volumeID})
		resultChan <- batcher.BatchResult[*types.VolumeStatusItem]{
			Result: results[volumeID],
			Err:    err,
		}
	}()
}

func TestIsVolumeInitialized(t *testing.T) {
	volID := "vol-test"
	volumeStatusInitialized := types.VolumeStatusItem{
		InitializationStatusDetails: nil,
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{{
				Name:   types.VolumeStatusNameInitializationState,
				Status: new("completed"),
			}},
		},
		VolumeId: new(volID),
	}
	volumeStatusInitializingNoEta := types.VolumeStatusItem{
		InitializationStatusDetails: &types.InitializationStatusDetails{
			EstimatedTimeToCompleteInSeconds: nil,
			InitializationType:               types.InitializationTypeDefault,
			Progress:                         nil,
		},
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{{
				Name:   types.VolumeStatusNameInitializationState,
				Status: new("initializing"),
			}},
		},
		VolumeId: new(volID),
	}
	volumeStatusInitializingYesEta := volumeStatusInitializingNoEta
	volumeStatusInitializingYesEta.InitializationStatusDetails = &types.InitializationStatusDetails{
		EstimatedTimeToCompleteInSeconds: ptr.Int64(60 * 10),
		InitializationType:               types.InitializationTypeProvisionedRate,
		Progress:                         ptr.Int64(64),
	}

	testCases := []struct {
		name      string
		dvsOutput *types.VolumeStatusItem
		// These cache test-case variables will pre-populate volumeInitializations cache
		cacheHit           bool
		cachedInitialized  bool
		cachedAddedETATime time.Duration
		expectedWait       time.Duration
		expErr             error
	}{
		{
			name:      "cache miss: DSV returns initialized",
			dvsOutput: &volumeStatusInitialized,
		},
		{
			name:      "cache miss: DSV returns initializing, no ETA",
			dvsOutput: &volumeStatusInitializingNoEta,
		},
		{
			name:      "cache miss: DSV returns initializing, yes ETA",
			dvsOutput: &volumeStatusInitializingYesEta,
		},
		{
			name:              "cache hit + volume initialized: don't call DSV",
			cacheHit:          true,
			cachedInitialized: true,
		},
		{
			name:         "cache hit + no ETA: call DSV slowly",
			cacheHit:     true,
			dvsOutput:    &volumeStatusInitialized,
			expectedWait: testInitializationSleep,
		},
		{
			name:               "cache hit + yes ETA: sleep then call DSV which returns initialized",
			cacheHit:           true,
			cachedAddedETATime: testInitializationSleep,
			dvsOutput:          &volumeStatusInitialized,
			expectedWait:       testInitializationSleep,
		},
		{
			name:               "cache hit + yes ETA: should have initialized, call DSV ASAP",
			dvsOutput:          &volumeStatusInitialized,
			cacheHit:           true,
			cachedAddedETATime: -time.Nanosecond,
		},
		{
			name:               "cache hit + passed ETA: DSV returns initializing with no ETA, so clear the ETA",
			dvsOutput:          &volumeStatusInitializingNoEta,
			cacheHit:           true,
			cachedAddedETATime: -time.Nanosecond,
		},
		{
			name: "edge case cache miss: DSV doesn't return initialization-state, still return true",
			dvsOutput: &types.VolumeStatusItem{
				VolumeStatus: &types.VolumeStatusInfo{
					Details: []types.VolumeStatusDetails{{
						Name:   types.VolumeStatusNameIoPerformance,
						Status: new("test-value"),
					}},
				},
				VolumeId: new(volID),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Prepare volumeInitializations cache
				volInitCache := expiringcache.New[string, volumeInitialization](cacheForgetDelay)
				if tc.cacheHit {
					vi := &volumeInitialization{
						initialized: tc.cachedInitialized,
					}
					if tc.cachedAddedETATime != 0 {
						vi.estimatedInitializationTime = time.Now().Add(tc.cachedAddedETATime)
					}
					volInitCache.Set(volID, vi)
				}

				mockCtrl := gomock.NewController(t)
				mockEC2 := NewMockEC2API(mockCtrl)
				c := &cloud{
					region:                "test-region",
					ec2:                   mockEC2,
					volumeInitializations: volInitCache,
					bm: &batcherManager{
						volumeStatusIDBatcherFast: newTestVolumeStatusBatcher(0, mockEC2),
						volumeStatusIDBatcherSlow: newTestVolumeStatusBatcher(testInitializationSleep, mockEC2),
					},
				}

				// If tc.dvsOutput nil, we should NOT expect a DVS call.
				if tc.dvsOutput != nil {
					mockEC2.EXPECT().DescribeVolumeStatus(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumeStatusInput{})).Return(&ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{*tc.dvsOutput}}, nil).MinTimes(1)
				}

				startTime := time.Now()
				res, err := c.IsVolumeInitialized(t.Context(), volID)

				if (err == nil) != (tc.expErr == nil) || !errors.Is(err, tc.expErr) {
					t.Fatalf("IsVolumeInitialized() didn't return expected err. Expected %v got %v", tc.expErr, err)
				}

				if tc.dvsOutput != nil && res != !isVolumeStatusInitializing(*tc.dvsOutput) {
					t.Fatalf("IsVolumeInitialized() returned wrong result. Expected %t got %t", !isVolumeStatusInitializing(*tc.dvsOutput), res)
				}

				if elapsed := time.Since(startTime); elapsed != tc.expectedWait {
					t.Fatalf("IsVolumeInitialized() waited %v before polling DescribeVolumeStatus, expected %v", elapsed, tc.expectedWait)
				}

				// Check cache after test
				if tc.dvsOutput != nil {
					confirmInitializationCacheUpdated(t, c.volumeInitializations, volID, *tc.dvsOutput)
				} else {
					confirmInitializationCacheUpdated(t, c.volumeInitializations, volID, volumeStatusInitialized)
				}
			})
		})
	}
}

// heldVolumeStatusBatcher keeps its first `hold` tasks without answering, like a slow batch that has not run yet.
// It answers later tasks with an error, so a fast check sent to it by mistake fails the test instead of panicking.
type heldVolumeStatusBatcher struct {
	hold        int
	resultChans []chan batcher.BatchResult[*types.VolumeStatusItem]
}

func (b *heldVolumeStatusBatcher) AddTask(_ string, resultChan chan batcher.BatchResult[*types.VolumeStatusItem]) {
	if len(b.resultChans) < b.hold {
		b.resultChans = append(b.resultChans, resultChan)
		return
	}
	go func() {
		resultChan <- batcher.BatchResult[*types.VolumeStatusItem]{Err: errors.New("unexpected slow batch task")}
	}()
}

func TestIsVolumeInitializedStopsAtDeadline(t *testing.T) {
	timeout := 15 * time.Second
	testCases := []struct {
		name   string
		newCtx func(parent context.Context) (context.Context, context.CancelFunc)
		expErr error
	}{
		{
			name: "deadline exceeded",
			newCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(parent, timeout)
			},
			expErr: context.DeadlineExceeded,
		},
		{
			// A real call usually ends this way: when the caller's deadline passes, gRPC cancels the request's ctx.
			name: "canceled",
			newCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(parent)
				time.AfterFunc(timeout, cancel)
				return ctx, cancel
			},
			expErr: context.Canceled,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				volID := "vol-test"
				// The volume is initializing with no estimate, so IsVolumeInitialized waits for the slow batcher.
				volInitCache := expiringcache.New[string, volumeInitialization](cacheForgetDelay)
				volInitCache.Set(volID, &volumeInitialization{initialized: false})
				slowBatcher := &heldVolumeStatusBatcher{hold: 1}
				mockEC2 := NewMockEC2API(gomock.NewController(t))
				// The fast batch takes time, so a fast check after the deadline makes the call return late.
				fastBatchDelay := time.Second
				c := &cloud{
					ec2:                   mockEC2,
					volumeInitializations: volInitCache,
					bm: &batcherManager{
						volumeStatusIDBatcherFast: newTestVolumeStatusBatcher(fastBatchDelay, mockEC2),
						volumeStatusIDBatcherSlow: slowBatcher,
					},
				}

				// Set the EC2 expectation before the first call, so an early DescribeVolumeStatus call fails the test instead of panicking.
				mockEC2.EXPECT().DescribeVolumeStatus(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumeStatusInput{})).Return(&ec2.DescribeVolumeStatusOutput{
					VolumeStatuses: []types.VolumeStatusItem{{
						VolumeId: aws.String(volID),
						VolumeStatus: &types.VolumeStatusInfo{
							Details: []types.VolumeStatusDetails{{Name: types.VolumeStatusNameInitializationState, Status: aws.String(VolumeStatusInitializedState)}},
						},
					}},
				}, nil)
				ctx, cancel := tc.newCtx(t.Context())
				defer cancel()

				var initialized bool
				var err error
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					initialized, err = c.IsVolumeInitialized(ctx, volID)
				}()
				synctest.Sleep(timeout - time.Nanosecond)
				// Until the call gives up, other calls must keep using the slow batch.
				volInit, ok := c.volumeInitializations.Get(volID)
				require.True(t, ok)
				assert.Zero(t, volInit.estimatedInitializationTime)
				synctest.Sleep(time.Nanosecond)
				require.Len(t, slowBatcher.resultChans, 1)
				select {
				case <-returned:
				default:
					// Release the call so the test fails instead of panicking with a synctest deadlock.
					slowBatcher.resultChans[0] <- batcher.BatchResult[*types.VolumeStatusItem]{}
					t.Error("IsVolumeInitialized did not return at the deadline")
					<-returned
					t.FailNow()
				}
				require.ErrorIs(t, err, tc.expErr)
				assert.False(t, initialized)

				// The real batcher sends with a blocking send, so this late send must not block.
				select {
				case slowBatcher.resultChans[0] <- batcher.BatchResult[*types.VolumeStatusItem]{}:
				default:
					t.Fatal("sending the late result would block the batcher")
				}

				// The first call set the estimate to now, so the next call waits only for the fast batch.
				nextCtx, nextCancel := context.WithTimeout(t.Context(), timeout)
				defer nextCancel()
				start := time.Now()
				initialized, err = c.IsVolumeInitialized(nextCtx, volID)
				require.NoError(t, err)
				assert.True(t, initialized)
				assert.Equal(t, fastBatchDelay, time.Since(start))
			})
		})
	}
}

func TestIsVolumeInitializedWaitsForFastBatchAfterDeadline(t *testing.T) {
	testCases := []struct {
		name string
		// estimateCached sets the cached estimate to now, as a call does when it stops waiting for a slow batch.
		estimateCached bool
	}{
		{name: "cache miss"},
		{name: "cache hit + ETA reached", estimateCached: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				volID := "vol-test"
				volInitCache := expiringcache.New[string, volumeInitialization](cacheForgetDelay)
				if tc.estimateCached {
					volInitCache.Set(volID, &volumeInitialization{estimatedInitializationTime: time.Now()})
				}
				mockEC2 := NewMockEC2API(gomock.NewController(t))
				// The fast batch takes longer than the ctx timeout, so ctx is done before its result arrives.
				fastBatchDelay := 20 * time.Second
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				// Let the fast batch finish even if IsVolumeInitialized returns early, so the test fails instead of panicking.
				defer time.Sleep(fastBatchDelay)
				c := &cloud{
					ec2:                   mockEC2,
					volumeInitializations: volInitCache,
					bm: &batcherManager{
						volumeStatusIDBatcherFast: newTestVolumeStatusBatcher(fastBatchDelay, mockEC2),
						volumeStatusIDBatcherSlow: &heldVolumeStatusBatcher{},
					},
				}
				mockEC2.EXPECT().DescribeVolumeStatus(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumeStatusInput{})).Return(&ec2.DescribeVolumeStatusOutput{
					VolumeStatuses: []types.VolumeStatusItem{{
						VolumeId: aws.String(volID),
						VolumeStatus: &types.VolumeStatusInfo{
							Details: []types.VolumeStatusDetails{{Name: types.VolumeStatusNameInitializationState, Status: aws.String(VolumeStatusInitializedState)}},
						},
					}},
				}, nil)

				initialized, err := c.IsVolumeInitialized(ctx, volID)
				require.NoError(t, err)
				assert.True(t, initialized)
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				// The result is cached, so the next retry returns true without calling DescribeVolumeStatus.
				// Check the cache before the retry, so a missing result fails the test instead of panicking.
				volInit, ok := c.volumeInitializations.Get(volID)
				require.True(t, ok)
				require.True(t, volInit.initialized)
				initialized, err = c.IsVolumeInitialized(ctx, volID)
				require.NoError(t, err)
				assert.True(t, initialized)
			})
		})
	}
}

func TestGetVolumeStatus(t *testing.T) {
	volumeStatus := types.VolumeStatusItem{
		VolumeId: aws.String(defaultVolumeID),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("stalled")},
			},
			Status: types.VolumeStatusInfoStatusImpaired,
		},
	}
	volumeNotFoundErr := &smithy.GenericAPIError{Code: "InvalidVolume.NotFound"}
	genericErr := errors.New("generic EC2 API error")

	testCases := []struct {
		name                 string
		dvsOutput            *ec2.DescribeVolumeStatusOutput
		dvsErr               error
		expectDescribeVolume bool
		volumeState          types.VolumeState
		describeVolumesErr   error
		expVolumeStatus      *types.VolumeStatusItem
		expErr               error
	}{
		{
			name:                 "success: volume in the in-use state",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			volumeState:          types.VolumeStateInUse,
			expVolumeStatus:      &volumeStatus,
		},
		{
			name:                 "success: volume in the available state",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			volumeState:          types.VolumeStateAvailable,
			expVolumeStatus:      &volumeStatus,
		},
		{
			name:   "fail: volume not found",
			dvsErr: volumeNotFoundErr,
			expErr: ErrNotFound,
		},
		{
			name:   "fail: invalid volume ID",
			dvsErr: &smithy.GenericAPIError{Code: "InvalidVolumeID.Malformed"},
			expErr: ErrNotFound,
		},
		{
			name:      "fail: DescribeVolumeStatus returned no volume",
			dvsOutput: &ec2.DescribeVolumeStatusOutput{},
			expErr:    ErrNotFound,
		},
		{
			name:                 "fail: DescribeVolumeStatus still returns a deleted volume",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			describeVolumesErr:   volumeNotFoundErr,
			expErr:               ErrNotFound,
		},
		{
			name:                 "fail: volume in the deleting state",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			volumeState:          types.VolumeStateDeleting,
			expErr:               ErrNotFound,
		},
		{
			name:                 "fail: volume in the deleted state",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			volumeState:          types.VolumeStateDeleted,
			expErr:               ErrNotFound,
		},
		{
			name:   "fail: DescribeVolumeStatus returned generic error",
			dvsErr: genericErr,
			expErr: genericErr,
		},
		{
			name:                 "fail: DescribeVolumes returned generic error",
			dvsOutput:            &ec2.DescribeVolumeStatusOutput{VolumeStatuses: []types.VolumeStatusItem{volumeStatus}},
			expectDescribeVolume: true,
			describeVolumesErr:   genericErr,
			expErr:               genericErr,
		},
	}

	for _, tc := range testCases {
		for _, batching := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s (batching %t)", tc.name, batching), func(t *testing.T) {
				mockCtrl := gomock.NewController(t)
				mockEC2 := NewMockEC2API(mockCtrl)
				c, ok := newCloud(mockEC2).(*cloud)
				if !ok {
					t.Fatalf("could not assert cloudInstance as type cloud, %v", c)
				}
				if batching {
					// A batcher manager without batchers: going through a batcher panics instead of hanging the test.
					c.bm = &batcherManager{}
				}

				// gomock.Eq(ctx) also checks that the calls are made with the caller's context.
				ctx := t.Context()
				mockEC2.EXPECT().DescribeVolumeStatus(gomock.Eq(ctx), gomock.Eq(&ec2.DescribeVolumeStatusInput{
					VolumeIds: []string{defaultVolumeID},
				})).Return(tc.dvsOutput, tc.dvsErr)
				if tc.expectDescribeVolume {
					mockEC2.EXPECT().DescribeVolumes(gomock.Eq(ctx), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{defaultVolumeID},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{{VolumeId: aws.String(defaultVolumeID), State: tc.volumeState}}}, tc.describeVolumesErr)
				}

				volumeStatus, err := c.GetVolumeStatus(ctx, defaultVolumeID)
				require.ErrorIs(t, err, tc.expErr)
				assert.Equal(t, tc.expVolumeStatus, volumeStatus)
			})
		}
	}
}

func TestListVolumeStatuses(t *testing.T) {
	volumeStatus := types.VolumeStatusItem{
		VolumeId: aws.String(defaultVolumeID),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("stalled")},
			},
			Status: types.VolumeStatusInfoStatusImpaired,
		},
	}
	impairedOrWarning := []types.Filter{
		{
			Name:   aws.String("volume-status.status"),
			Values: []string{"impaired", "warning"},
		},
	}
	genericErr := errors.New("generic EC2 API error")

	testCases := []struct {
		name        string
		maxResults  int32
		nextToken   string
		expDVSInput *ec2.DescribeVolumeStatusInput
		dvsOutput   *ec2.DescribeVolumeStatusOutput
		dvsErr      error
		expResponse *ListVolumeStatusesResponse
		expErr      error
	}{
		{
			name: "success: default page size",
			expDVSInput: &ec2.DescribeVolumeStatusInput{
				Filters:    impairedOrWarning,
				MaxResults: aws.Int32(1000),
			},
			dvsOutput: &ec2.DescribeVolumeStatusOutput{
				VolumeStatuses: []types.VolumeStatusItem{volumeStatus},
				NextToken:      aws.String("next-token"),
			},
			expResponse: &ListVolumeStatusesResponse{
				VolumeStatuses: []types.VolumeStatusItem{volumeStatus},
				NextToken:      "next-token",
			},
		},
		{
			name:       "success: max results and next token",
			maxResults: 5,
			nextToken:  "token",
			expDVSInput: &ec2.DescribeVolumeStatusInput{
				Filters:    impairedOrWarning,
				MaxResults: aws.Int32(5),
				NextToken:  aws.String("token"),
			},
			dvsOutput:   &ec2.DescribeVolumeStatusOutput{},
			expResponse: &ListVolumeStatusesResponse{},
		},
		{
			name:       "fail: max results 1, below the EC2 minimum",
			maxResults: 1,
			expErr:     ErrInvalidMaxResults,
		},
		{
			name:       "fail: max results 4, below the EC2 minimum",
			maxResults: 4,
			expErr:     ErrInvalidMaxResults,
		},
		{
			name: "fail: DescribeVolumeStatus returned generic error",
			expDVSInput: &ec2.DescribeVolumeStatusInput{
				Filters:    impairedOrWarning,
				MaxResults: aws.Int32(1000),
			},
			dvsErr: genericErr,
			expErr: genericErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()
			if tc.expDVSInput != nil {
				mockEC2.EXPECT().DescribeVolumeStatus(gomock.Eq(ctx), gomock.Eq(tc.expDVSInput)).Return(tc.dvsOutput, tc.dvsErr)
			}

			response, err := c.ListVolumeStatuses(ctx, tc.maxResults, tc.nextToken)
			require.ErrorIs(t, err, tc.expErr)
			assert.Equal(t, tc.expResponse, response)
		})
	}
}

func TestDryRun(t *testing.T) {
	testCases := []struct {
		name                string
		errCode             string
		attemptDryRunBefore bool
		attemptDryRunAfter  bool
		dryRunAttempts      int
		expectedErr         bool
	}{
		{
			name:                "Successful DryRunOperation",
			errCode:             "DryRunOperation",
			attemptDryRunBefore: true,
			attemptDryRunAfter:  false,
			dryRunAttempts:      1,
			expectedErr:         false,
		},
		{
			name:                "Skip DryRun",
			attemptDryRunBefore: false,
			attemptDryRunAfter:  false,
			dryRunAttempts:      1,
			expectedErr:         false,
		},
		{
			name:                "Failed DryRun",
			errCode:             "UnexpectedErr",
			attemptDryRunBefore: true,
			attemptDryRunAfter:  true,
			dryRunAttempts:      1,
			expectedErr:         true,
		},
		{
			name:                "Fail, fail, successful DryRun",
			errCode:             "UnexpectedErr",
			attemptDryRunBefore: true,
			attemptDryRunAfter:  true,
			dryRunAttempts:      3,
			expectedErr:         true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := &cloud{
				region: "test-region",
				ec2:    mockEC2,
			}
			c.attemptDryRun.Store(tc.attemptDryRunBefore)

			if tc.attemptDryRunBefore {
				mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), gomock.Eq(&ec2.DescribeAvailabilityZonesInput{DryRun: aws.Bool(true)}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
					Code: tc.errCode,
				}).Times(tc.dryRunAttempts)
			}

			var err error
			for range tc.dryRunAttempts {
				err = c.DryRun(context.Background())
			}

			assert.Equal(t, tc.attemptDryRunAfter, c.attemptDryRun.Load())

			if tc.expectedErr {
				assert.Error(t, err)
			}
		})
	}
}

func TestExtractMaxIOPSFromError(t *testing.T) {
	testCases := []struct {
		name            string
		err             error
		expectedMaxIOPS int32
		volumeType      string
		expErr          bool
	}{
		{
			name:            "Success: Properly gets expectedMaxIOPS from gp3 Error",
			err:             errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 200000 is too high; maximum is 80000."),
			expectedMaxIOPS: 80000,
			volumeType:      "gp3",
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from gp3a Error",
			err:             errors.New("operation error EC2: CreateVolume, api error InvalidParameterValue: Volume iops of 2147483647 is too high; maximum is 16000."),
			expectedMaxIOPS: 16000,
			volumeType:      VolumeTypeGP3A,
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from io2 Error",
			err:             errors.New("An error occurred (InvalidParameterCombination) when calling the CreateVolume operation: io2 volumes configured with greater than 64 TiB or 256K IOPS or 1000:1 IOPS:GB ratio are not supported."),
			expectedMaxIOPS: 256000,
			volumeType:      "io2",
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from io2a Error",
			err:             errors.New("operation error EC2: CreateVolume, api error InvalidParameterValue: Volume iops of 2147483647 is too high; maximum is 256000."),
			expectedMaxIOPS: 256000,
			volumeType:      VolumeTypeIO2A,
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from io2a Error expressed in thousands",
			err:             errors.New("An error occurred (InvalidParameterCombination) when calling the CreateVolume operation: io2a volumes configured with greater than 64 TiB or 256K IOPS or 1000:1 IOPS:GB ratio are not supported."),
			expectedMaxIOPS: 256000,
			volumeType:      VolumeTypeIO2A,
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from other possible io2 Error",
			err:             errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 300000 is too high; maximum is 256000."),
			expectedMaxIOPS: 256000,
			volumeType:      "io2",
		},
		{
			name:            "Success: Properly gets expectedMaxIOPS from io1 Error",
			err:             errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 200000 is too high; maximum is 64000."),
			expectedMaxIOPS: 64000,
			volumeType:      "io1",
		},
		{
			name:            "Failure: Returns error if it cannot get expectedMaxIOPS",
			err:             errors.New("Bad Error Message"),
			expectedMaxIOPS: 0,
			volumeType:      "gp3",
			expErr:          true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := extractMaxIOPSFromError(tc.err.Error(), tc.volumeType)

			if result != tc.expectedMaxIOPS {
				t.Fatalf("extractMaxIOPSFromError() failed: expected %d, got %d", tc.expectedMaxIOPS, result)
			}

			if tc.expErr {
				if err == nil {
					t.Fatalf("extractMaxIOPSFromError() failed: expected error, got nothing")
				}
			}
		})
	}
}

func TestCapIOPS(t *testing.T) {
	gp3Limits := iopsLimits{
		maxIops:      gp3FallbackMaxIOPS,
		minIops:      gp3MinTotalIOPS,
		maxIopsPerGb: gp3MaxIOPSPerGB,
	}
	testCases := []struct {
		name                 string
		requestedCapacityGiB int32
		requestedIops        int32
		iopsLimits           iopsLimits
		allowIncrease        bool
		expectedIops         int32
	}{
		{
			name:                 "zero request uses default",
			requestedCapacityGiB: 1,
			iopsLimits:           gp3Limits,
		},
		{
			name:                 "below minimum remains unchanged",
			requestedCapacityGiB: 1,
			requestedIops:        2999,
			iopsLimits:           gp3Limits,
			expectedIops:         2999,
		},
		{
			name:                 "below minimum increases when enabled",
			requestedCapacityGiB: 1,
			requestedIops:        2999,
			iopsLimits:           gp3Limits,
			allowIncrease:        true,
			expectedIops:         gp3MinTotalIOPS,
		},
		{
			name:                 "minimum size caps at baseline",
			requestedCapacityGiB: 1,
			requestedIops:        3001,
			iopsLimits:           gp3Limits,
			expectedIops:         gp3MinTotalIOPS,
		},
		{
			name:                 "below ratio crossover caps at baseline",
			requestedCapacityGiB: 5,
			requestedIops:        3001,
			iopsLimits:           gp3Limits,
			expectedIops:         gp3MinTotalIOPS,
		},
		{
			name:                 "ratio crossover caps at baseline",
			requestedCapacityGiB: 6,
			requestedIops:        3001,
			iopsLimits:           gp3Limits,
			expectedIops:         gp3MinTotalIOPS,
		},
		{
			name:                 "above ratio crossover caps at ratio",
			requestedCapacityGiB: 7,
			requestedIops:        3501,
			iopsLimits:           gp3Limits,
			expectedIops:         3500,
		},
		{
			name:                 "global maximum takes precedence",
			requestedCapacityGiB: 100,
			requestedIops:        gp3FallbackMaxIOPS + 1,
			iopsLimits:           gp3Limits,
			expectedIops:         gp3FallbackMaxIOPS,
		},
		{
			name:                 "no limits leaves request unchanged",
			requestedCapacityGiB: 1,
			requestedIops:        3001,
			expectedIops:         3001,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualIops := capIOPS(VolumeTypeGP3, tc.requestedCapacityGiB, tc.requestedIops, tc.iopsLimits, tc.allowIncrease)
			assert.Equal(t, tc.expectedIops, actualIops)
		})
	}
}

func TestGetVolumeLimits(t *testing.T) {
	testCases := []struct {
		name            string
		volumeType      string
		cacheKey        string
		cachedLimits    *iopsLimits
		createVolumeErr error
		expectedLimits  iopsLimits
		expectCaching   bool
		azParams        getVolumeLimitsParams
	}{
		{
			name:       "cache hit: gp3 with az",
			volumeType: VolumeTypeGP3,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			cacheKey: "gp3|us-west-2a||",
			cachedLimits: &iopsLimits{
				maxIops:      80000,
				minIops:      3000,
				maxIopsPerGb: 500,
			},
			expectedLimits: iopsLimits{
				maxIops:      80000,
				minIops:      3000,
				maxIopsPerGb: 500,
			},
			expectCaching: true,
		},
		{
			name:       "cache hit: io1 with zone id",
			volumeType: VolumeTypeIO1,
			azParams: getVolumeLimitsParams{
				availabilityZoneId: *aws.String("use2-az1"),
			},
			cacheKey: "io1||use2-az1|",
			cachedLimits: &iopsLimits{
				maxIops:      64000,
				minIops:      100,
				maxIopsPerGb: 50,
			},
			expectedLimits: iopsLimits{
				maxIops:      64000,
				minIops:      100,
				maxIopsPerGb: 50,
			},
			expectCaching: true,
		},
		{
			name:       "cache miss: gp3 dry run success extracts max IOPS",
			volumeType: VolumeTypeGP3,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 200000 is too high; maximum is 16000."),
			expectedLimits: iopsLimits{
				maxIops:      16000,
				minIops:      3000,
				maxIopsPerGb: 500,
			},
			expectCaching: true,
		},
		{
			name:       "cache miss: io2 dry run success extracts max IOPS",
			volumeType: VolumeTypeIO2,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: errors.New("An error occurred (InvalidParameterCombination) when calling the CreateVolume operation: io2 volumes configured with greater than 64 TiB or 256K IOPS or 1000:1 IOPS:GB ratio are not supported."),
			expectedLimits: iopsLimits{
				maxIops:      256000,
				minIops:      100,
				maxIopsPerGb: 1000,
			},
			expectCaching: true,
		},
		{
			name:       "cache miss: io2a uses io2 limits",
			volumeType: VolumeTypeIO2A,
			azParams: getVolumeLimitsParams{
				availabilityZoneId: *aws.String("use1-az1"),
			},
			createVolumeErr: errors.New("operation error EC2: CreateVolume, api error InvalidParameterValue: Volume iops of 2147483647 is too high; maximum is 256000."),
			expectedLimits: iopsLimits{
				maxIops:      256000,
				minIops:      100,
				maxIopsPerGb: 1000,
			},
			expectCaching: true,
		},
		{
			name:            "cache miss: gp3a fallback to hardcoded limits",
			volumeType:      VolumeTypeGP3A,
			createVolumeErr: errors.New("Generic error message"),
			expectedLimits: iopsLimits{
				maxIops:      gp3FallbackMaxIOPS,
				minIops:      gp3aMinTotalIOPS,
				maxIopsPerGb: gp3MaxIOPSPerGB,
			},
			expectCaching: false,
		},
		{
			name:            "cache miss: io2a fallback to hardcoded limits",
			volumeType:      VolumeTypeIO2A,
			createVolumeErr: errors.New("Generic error message"),
			expectedLimits: iopsLimits{
				maxIops:      io2FallbackMaxIOPS,
				minIops:      io2MinTotalIOPS,
				maxIopsPerGb: io2MaxIOPSPerGB,
			},
			expectCaching: false,
		},
		{
			name:       "cache miss: gp3a uses lower IOPS floor",
			volumeType: VolumeTypeGP3A,
			azParams: getVolumeLimitsParams{
				availabilityZoneId: *aws.String("use1-az1"),
			},
			createVolumeErr: errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 200000 is too high; maximum is 16000."),
			expectedLimits: iopsLimits{
				maxIops:      16000,
				minIops:      1000,
				maxIopsPerGb: 500,
			},
			expectCaching: true,
		},
		{
			name:       "cache miss: io1 fallback to hardcoded limits",
			volumeType: VolumeTypeIO1,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: errors.New("Generic error message"),
			expectedLimits: iopsLimits{
				maxIops:      io1FallbackMaxIOPS,
				minIops:      100,
				maxIopsPerGb: 50,
			},
			expectCaching: false,
		},
		{
			name:       "cache miss: gp2 no IOPS limits",
			volumeType: VolumeTypeGP2,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: errors.New("Generic error"),
			expectedLimits: iopsLimits{
				maxIops:      0,
				minIops:      0,
				maxIopsPerGb: 0,
			},
			expectCaching: false,
		},
		{
			name:       "cache miss: with outpost arn",
			volumeType: VolumeTypeGP3,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
				outpostArn:       *aws.String("arn:aws:outposts:us-west-2:123456789012:outpost/op-1234567890abcdef0"),
			},
			createVolumeErr: errors.New("An error occurred (InvalidParameterValue) when calling the CreateVolume operation: Volume iops of 200000 is too high; maximum is 8000."),
			expectedLimits: iopsLimits{
				maxIops:      8000,
				minIops:      3000,
				maxIopsPerGb: 500,
			},
			expectCaching: true,
		},
		{
			name:       "invalid volume type",
			volumeType: "invalid",
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: errors.New("The parameter iops is not supported for gp2 volumes."),
			expectedLimits: iopsLimits{
				maxIops: 0,
			},
			expectCaching: true,
		},
		{
			name:       "cache miss: dry run unexpected success, use fallback limits",
			volumeType: VolumeTypeGP3,
			azParams: getVolumeLimitsParams{
				availabilityZone: *aws.String("us-west-2a"),
			},
			createVolumeErr: nil,
			expectedLimits: iopsLimits{
				maxIops:      gp3FallbackMaxIOPS,
				minIops:      3000,
				maxIopsPerGb: 500,
			},
			expectCaching: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)

			c := &cloud{
				region:           "us-west-2",
				ec2:              mockEC2,
				latestIOPSLimits: expiringcache.New[string, iopsLimits](iopsLimitCacheForgetDelay),
			}

			if tc.cachedLimits != nil {
				c.latestIOPSLimits.Set(tc.cacheKey, tc.cachedLimits)
			}

			if tc.cachedLimits == nil {
				mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
					func(ctx context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
						if input.DryRun == nil || !*input.DryRun {
							t.Error("Expected DryRun to be true")
						}
						if input.Iops == nil || *input.Iops != math.MaxInt32 {
							t.Error("Expected IOPS to be set to MaxInt32")
						}
						if input.VolumeType != types.VolumeType(tc.volumeType) {
							t.Errorf("Expected volume type %q, got %q", tc.volumeType, input.VolumeType)
						}
						if got := aws.ToString(input.AvailabilityZone); got != tc.azParams.availabilityZone {
							t.Errorf("Expected availability zone %q, got %q", tc.azParams.availabilityZone, got)
						}
						if got := aws.ToString(input.AvailabilityZoneId); got != tc.azParams.availabilityZoneId {
							t.Errorf("Expected availability zone ID %q, got %q", tc.azParams.availabilityZoneId, got)
						}
						if got := aws.ToString(input.OutpostArn); got != tc.azParams.outpostArn {
							t.Errorf("Expected Outpost ARN %q, got %q", tc.azParams.outpostArn, got)
						}
						return nil, tc.createVolumeErr
					})
			}

			ctx := context.Background()
			limits := c.getVolumeLimits(ctx, tc.volumeType, tc.azParams)

			if limits.maxIops != tc.expectedLimits.maxIops {
				t.Errorf("Expected maxIops %d, got %d", tc.expectedLimits.maxIops, limits.maxIops)
			}
			if limits.minIops != tc.expectedLimits.minIops {
				t.Errorf("Expected minIops %d, got %d", tc.expectedLimits.minIops, limits.minIops)
			}
			if limits.maxIopsPerGb != tc.expectedLimits.maxIopsPerGb {
				t.Errorf("Expected maxIopsPerGb %d, got %d", tc.expectedLimits.maxIopsPerGb, limits.maxIopsPerGb)
			}

			// Verify cache is updated for non-cached scenarios
			if tc.cachedLimits == nil {
				cacheKey := fmt.Sprintf("%s|%s|%s|%s", tc.volumeType, tc.azParams.availabilityZone, tc.azParams.availabilityZoneId, tc.azParams.outpostArn)

				cachedValue, ok := c.latestIOPSLimits.Get(cacheKey)
				if tc.expectCaching {
					if !ok {
						t.Error("Expected value to be cached")
					} else if *cachedValue != limits {
						t.Error("Cached value doesn't match returned value")
					}
				} else {
					if ok {
						t.Error("Expected value NOT to be cached when using fallback")
					}
				}
			}

			mockCtrl.Finish()
		})
	}
}

func TestGetVolumeLimitsMultiAZ(t *testing.T) {
	configurationType := types.MultiAzConfigurationTypeMultiAz1
	params := getVolumeLimitsParams{
		availabilityZone:  "us-west-2a",
		configurationType: &configurationType,
		standbyZones:      []AvailabilityZone{{Name: "us-west-2b"}},
	}

	mockEC2 := NewMockEC2API(gomock.NewController(t))
	mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
		func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
			require.NotNil(t, input.MultiAvailabilityZoneConfiguration)
			assert.Equal(t, configurationType, input.MultiAvailabilityZoneConfiguration.ConfigurationType)
			require.Len(t, input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones, 1)
			assert.Equal(t, "us-west-2b", aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZone))
			return nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")
		},
	)

	c := &cloud{
		region:           "us-west-2",
		ec2:              mockEC2,
		latestIOPSLimits: expiringcache.New[string, iopsLimits](iopsLimitCacheForgetDelay),
	}
	limits := c.getVolumeLimits(t.Context(), VolumeTypeGP3, params)

	assert.Equal(t, int32(16000), limits.maxIops)
	_, ok := c.latestIOPSLimits.Get(getVolumeLimitsCacheKey(VolumeTypeGP3, params))
	assert.True(t, ok)
}

func confirmInitializationCacheUpdated(tb testing.TB, cache expiringcache.ExpiringCache[string, volumeInitialization], volID string, dvsOutput types.VolumeStatusItem) {
	tb.Helper()

	wasVolumeInitializing := isVolumeStatusInitializing(dvsOutput)

	val, ok := cache.Get(volID)
	switch {
	// Check 1: Cache entry should always exist
	case !ok:
		tb.Fatalf("IsVolumeInitialized() did not cache DescribeVolumeStatus result for volume %s", volID)
	// Check 2: Cache entry should match initialization state of DescribeVolumeStatus output
	case wasVolumeInitializing == val.initialized:
		tb.Fatalf("IsVolumeInitialized() did not cache DescribeVolumeStatus result correctly for volume %s. Expected initialized to be %t got %t", volID, !wasVolumeInitializing, val.initialized)
	// Check 3: Cache should have estimated initialization time if volume initializing at provisioned rate
	case dvsOutput.InitializationStatusDetails != nil &&
		dvsOutput.InitializationStatusDetails.EstimatedTimeToCompleteInSeconds != nil &&
		val.estimatedInitializationTime.IsZero():
		tb.Fatalf("IsVolumeInitialized() did not cache DescribeVolumeStatus result correctly for volume %s. Expected estimatedInitializationTime to be non-zero because volume created with initializationRate", volID)
	// Check 4: Cache should not have estimated initialization time if volume status didn't have estimated initialization time
	case wasVolumeInitializing &&
		(dvsOutput.InitializationStatusDetails == nil || dvsOutput.InitializationStatusDetails.EstimatedTimeToCompleteInSeconds == nil) &&
		!val.estimatedInitializationTime.IsZero():
		tb.Fatalf("IsVolumeInitialized() did not cache DescribeVolumeStatus result correctly for volume %s. Expected estimatedInitializationTime to be zero because DescribeVolumeStatus returned no estimated time", volID)
	default:
		return
	}
}

func testVolumeWaitParameters() volumeWaitParameters {
	testBackoff := wait.Backoff{
		Duration: 100 * time.Millisecond,
		Factor:   1,
		Steps:    3,
	}

	return volumeWaitParameters{
		creationInitialDelay: 0,
		creationBackoff:      testBackoff,
		attachmentBackoff:    testBackoff,
		failoverBackoff:      testBackoff,
		failoverIncorrectStateBackoff: wait.Backoff{
			Duration: 100 * time.Millisecond,
			Factor:   1,
			Steps:    2,
		},
		modificationBackoff: testBackoff,
	}
}

func newCloud(mockEC2 util.EC2API) Cloud {
	c := &cloud{
		region:                "test-region",
		accountID:             "123456789012",
		dm:                    dm.NewDeviceManager(),
		ec2:                   mockEC2,
		rm:                    newRetryManager(),
		vwp:                   testVolumeWaitParameters(),
		likelyBadDeviceNames:  expiringcache.New[string, sync.Map](cacheForgetDelay),
		latestClientTokens:    expiringcache.New[string, int](cacheForgetDelay),
		volumeInitializations: expiringcache.New[string, volumeInitialization](cacheForgetDelay),
		latestIOPSLimits:      expiringcache.New[string, iopsLimits](iopsLimitCacheForgetDelay),
		cardCountCache:        expiringcache.New[string, int](cacheForgetDelay),
		selectedStandbyZones:  expiringcache.New[string, []AvailabilityZone](standbyZoneCacheForgetDelay),
	}
	return c
}

func newDescribeInstancesOutput(nodeID string, volumeID ...string) *ec2.DescribeInstancesOutput {
	instance := types.Instance{
		InstanceId: aws.String(nodeID),
	}

	if len(volumeID) > 0 && volumeID[0] != "" {
		instance.BlockDeviceMappings = []types.InstanceBlockDeviceMapping{
			{
				DeviceName: aws.String(defaultPath),
				Ebs: &types.EbsInstanceBlockDevice{
					VolumeId: aws.String(volumeID[0]),
				},
			},
		}
	}

	return &ec2.DescribeInstancesOutput{
		Reservations: []types.Reservation{
			{
				Instances: []types.Instance{
					instance,
				},
			},
		},
	}
}

func newFakeInstance(instanceID, volumeID, devicePath string) types.Instance {
	return types.Instance{
		InstanceId: aws.String(instanceID),
		BlockDeviceMappings: []types.InstanceBlockDeviceMapping{
			{
				DeviceName: aws.String(devicePath),
				Ebs:        &types.EbsInstanceBlockDevice{VolumeId: &volumeID},
			},
		},
	}
}

func createVolumeRequest(volumeID string) *ec2.DescribeVolumesInput {
	return &ec2.DescribeVolumesInput{
		VolumeIds: []string{volumeID},
	}
}

func createInstanceRequest(nodeID string) *ec2.DescribeInstancesInput {
	return &ec2.DescribeInstancesInput{
		InstanceIds: []string{nodeID},
	}
}

func createAttachRequest(volumeID, nodeID, path string) *ec2.AttachVolumeInput {
	return &ec2.AttachVolumeInput{
		Device:     aws.String(path),
		InstanceId: aws.String(nodeID),
		VolumeId:   aws.String(volumeID),
	}
}

func createAttachRequestWithCardIndex(volumeID, nodeID, path string, cardIndex *int32) *ec2.AttachVolumeInput {
	return &ec2.AttachVolumeInput{
		Device:       aws.String(path),
		InstanceId:   aws.String(nodeID),
		VolumeId:     aws.String(volumeID),
		EbsCardIndex: cardIndex,
	}
}

func createDetachRequest(volumeID, nodeID string) *ec2.DetachVolumeInput {
	return &ec2.DetachVolumeInput{
		VolumeId:   aws.String(volumeID),
		InstanceId: aws.String(nodeID),
	}
}

func createDescribeVolumesOutput(volumeIDs []*string, nodeID, path, state string) *ec2.DescribeVolumesOutput {
	volumes := make([]types.Volume, 0, len(volumeIDs))

	for _, volumeID := range volumeIDs {
		volumes = append(volumes, types.Volume{
			VolumeId: volumeID,
			Attachments: []types.VolumeAttachment{
				{
					Device:             aws.String(path),
					InstanceId:         aws.String(nodeID),
					State:              types.VolumeAttachmentState(state),
					AssociatedResource: aws.String("arn:aws:sagemaker:us-east-1:123456789012:cluster/cluster1-i-1234567890"),
				},
			},
		})
	}

	return &ec2.DescribeVolumesOutput{
		Volumes: volumes,
	}
}

func TestGetVolumeIDByNodeAndDevice(t *testing.T) {
	testCases := []struct {
		name          string
		nodeID        string
		deviceName    string
		instance      *types.Instance
		instanceErr   error
		expectedVolID string
		expectError   bool
	}{
		{
			name:       "success: volume found at device",
			nodeID:     "i-1234567890",
			deviceName: "/dev/xvdf",
			instance: &types.Instance{
				InstanceId:     aws.String("i-1234567890"),
				RootDeviceName: aws.String("/dev/xvda"),
				BlockDeviceMappings: []types.InstanceBlockDeviceMapping{
					{
						DeviceName: aws.String("/dev/xvdf"),
						Ebs: &types.EbsInstanceBlockDevice{
							VolumeId: aws.String("vol-test-123"),
						},
					},
				},
			},
			expectedVolID: "vol-test-123",
			expectError:   false,
		},
		{
			name:       "fail: device is root device",
			nodeID:     "i-1234567890",
			deviceName: "/dev/xvda",
			instance: &types.Instance{
				InstanceId:     aws.String("i-1234567890"),
				RootDeviceName: aws.String("/dev/xvda"),
				BlockDeviceMappings: []types.InstanceBlockDeviceMapping{
					{
						DeviceName: aws.String("/dev/xvda"),
						Ebs: &types.EbsInstanceBlockDevice{
							VolumeId: aws.String("vol-root-123"),
						},
					},
				},
			},
			expectError: true,
		},
		{
			name:       "fail: volume not found at device",
			nodeID:     "i-1234567890",
			deviceName: "/dev/xvdz",
			instance: &types.Instance{
				InstanceId:     aws.String("i-1234567890"),
				RootDeviceName: aws.String("/dev/xvda"),
				BlockDeviceMappings: []types.InstanceBlockDeviceMapping{
					{
						DeviceName: aws.String("/dev/xvdf"),
						Ebs: &types.EbsInstanceBlockDevice{
							VolumeId: aws.String("vol-test-123"),
						},
					},
				},
			},
			expectError: true,
		},
		{
			name:        "fail: getInstance error",
			nodeID:      "i-1234567890",
			deviceName:  "/dev/xvdf",
			instanceErr: errors.New("instance not found"),
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := t.Context()

			expectedInput := &ec2.DescribeInstancesInput{
				InstanceIds: []string{tc.nodeID},
			}

			if tc.instanceErr != nil {
				mockEC2.EXPECT().DescribeInstances(t.Context(), gomock.Eq(expectedInput)).Return(nil, tc.instanceErr)
			} else if tc.instance != nil {
				mockEC2.EXPECT().DescribeInstances(t.Context(), gomock.Eq(expectedInput)).Return(
					&ec2.DescribeInstancesOutput{
						Reservations: []types.Reservation{
							{
								Instances: []types.Instance{*tc.instance},
							},
						},
					}, nil)
			}

			volumeID, err := c.GetVolumeIDByNodeAndDevice(ctx, tc.nodeID, tc.deviceName)

			if tc.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedVolID, volumeID)
			}

			mockCtrl.Finish()
		})
	}
}

func TestCheckIfIopsIncreaseOnExpansion(t *testing.T) {
	testCases := []struct {
		name                      string
		tags                      []types.Tag
		expectedAllowAutoIncrease bool
		expectedIopsPerGb         int32
		expectedError             bool
	}{
		{
			name: "both tags present with valid values",
			tags: []types.Tag{
				{Key: aws.String(IOPSPerGBKey), Value: aws.String("10")},
				{Key: aws.String(AllowAutoIOPSIncreaseOnModifyKey), Value: aws.String("true")},
			},
			expectedAllowAutoIncrease: true,
			expectedIopsPerGb:         10,
			expectedError:             false,
		},
		{
			name: "only IOPSPerGB tag present",
			tags: []types.Tag{
				{Key: aws.String(IOPSPerGBKey), Value: aws.String("5")},
			},
			expectedAllowAutoIncrease: false,
			expectedIopsPerGb:         5,
			expectedError:             false,
		},
		{
			name: "only AllowAutoIOPSIncrease tag present",
			tags: []types.Tag{
				{Key: aws.String(AllowAutoIOPSIncreaseOnModifyKey), Value: aws.String("false")},
			},
			expectedAllowAutoIncrease: false,
			expectedIopsPerGb:         0,
			expectedError:             false,
		},
		{
			name:                      "no relevant tags",
			tags:                      []types.Tag{},
			expectedAllowAutoIncrease: false,
			expectedIopsPerGb:         0,
			expectedError:             false,
		},
		{
			name: "invalid IOPSPerGB value",
			tags: []types.Tag{
				{Key: aws.String(IOPSPerGBKey), Value: aws.String("invalid")},
			},
			expectedAllowAutoIncrease: false,
			expectedIopsPerGb:         0,
			expectedError:             true,
		},
		{
			name: "invalid AllowAutoIOPSIncrease value",
			tags: []types.Tag{
				{Key: aws.String(AllowAutoIOPSIncreaseOnModifyKey), Value: aws.String("invalid")},
			},
			expectedAllowAutoIncrease: false,
			expectedIopsPerGb:         0,
			expectedError:             true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := &cloud{}

			allowAutoIncrease, iopsPerGb, err := c.checkIfIopsIncreaseOnExpansion(tc.tags)

			if tc.expectedError {
				require.Error(t, err)
				require.ErrorIs(t, err, ErrInvalidArgument)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedAllowAutoIncrease, allowAutoIncrease)
				assert.Equal(t, tc.expectedIopsPerGb, iopsPerGb)
			}
		})
	}
}

func TestRemoveLikelyBadIds(t *testing.T) {
	testCases := []struct {
		name                 string
		input                []string
		cachedBadIds         []string
		expectedResultInput  []string
		expectedResultBadIds []string
	}{
		{
			name:                "success: no cached bad IDs",
			input:               []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939", "vol-0d9f2b8e4a7c1f53301"},
			cachedBadIds:        []string{},
			expectedResultInput: []string{"vol-0d9f2b8e4a7c1f53301", "vol-0c7e1a5f8b2d4c6939", "vol-0f8a2c4e6b9d1e5787"},
		},
		{
			name:                 "success: filter out cached bad IDs",
			input:                []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939", "vol-0d9f2b8e4a7c1f53301"},
			cachedBadIds:         []string{"vol-0c7e1a5f8b2d4c6939"},
			expectedResultInput:  []string{"vol-0d9f2b8e4a7c1f53301", "vol-0f8a2c4e6b9d1e5787"},
			expectedResultBadIds: []string{"vol-0c7e1a5f8b2d4c6939"},
		},
		{
			name:                 "success: filter out multiple cached bad IDs",
			input:                []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939", "vol-0d9f2b8e4a7c1f53301", "vol-0b4f7d2a9e6c8b1939"},
			cachedBadIds:         []string{"vol-0c7e1a5f8b2d4c6939", "vol-0b4f7d2a9e6c8b1939"},
			expectedResultInput:  []string{"vol-0d9f2b8e4a7c1f53301", "vol-0f8a2c4e6b9d1e5787"},
			expectedResultBadIds: []string{"vol-0b4f7d2a9e6c8b1939", "vol-0c7e1a5f8b2d4c6939"},
		},
		{
			name:                 "success: all IDs are bad",
			input:                []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"},
			cachedBadIds:         []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"},
			expectedResultBadIds: []string{"vol-0c7e1a5f8b2d4c6939", "vol-0f8a2c4e6b9d1e5787"},
		},
		{
			name:         "success: empty input list",
			input:        []string{},
			cachedBadIds: []string{"vol-0f8a2c4e6b9d1e5787"},
		},
		{
			name:                "success: no cache entry exists",
			input:               []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"},
			expectedResultInput: []string{"vol-0c7e1a5f8b2d4c6939", "vol-0f8a2c4e6b9d1e5787"},
		},
		{
			name:                "success: cache has volumes not in current request",
			input:               []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"},
			cachedBadIds:        []string{"vol-7f8a2c4e6b9d1e5787", "vol-7c7e1a5f8b2d4c6939"},
			expectedResultInput: []string{"vol-0c7e1a5f8b2d4c6939", "vol-0f8a2c4e6b9d1e5787"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := expiringcache.New[string, struct{}](cacheForgetDelay)

			if tc.cachedBadIds != nil {
				for _, badId := range tc.cachedBadIds {
					cache.Set(badId, &struct{}{})
				}
			}
			goodIds, likelyBadIds := removeLikelyBadIds(cache, tc.input)

			assert.Equal(t, tc.expectedResultInput, goodIds)
			assert.Equal(t, tc.expectedResultBadIds, likelyBadIds)
		})
	}
}

func TestExecBatchCaching(t *testing.T) {
	t.Run("volumes: error adds ID to cache", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)

		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
			VolumeIds: []string{"vol-0c7e1a5f8b2d4c6939", "vol-0f8a2c4e6b9d1e5787"},
		})).Return(nil, errors.New("InvalidVolume.NotFound: vol-0c7e1a5f8b2d4c6939")).Times(1)

		_, err := execBatchDescribeVolumes(mockEC2, []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"}, volumeIDBatcher, cache)
		require.Error(t, err)
		_, exists := cache.Get("vol-0c7e1a5f8b2d4c6939")
		assert.True(t, exists, "vol-0c7e1a5f8b2d4c6939 should be cached after error")
	})

	t.Run("volumes: cached bad ID retried separately on success", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)
		cache.Set("vol-0c7e1a5f8b2d4c6939", &struct{}{})

		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
			VolumeIds: []string{"vol-0f8a2c4e6b9d1e5787"},
		})).Return(&ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{{VolumeId: aws.String("vol-0f8a2c4e6b9d1e5787")}},
		}, nil).Times(1)
		mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
			VolumeIds: []string{"vol-0c7e1a5f8b2d4c6939"},
		})).Return(&ec2.DescribeVolumesOutput{
			Volumes: []types.Volume{{VolumeId: aws.String("vol-0c7e1a5f8b2d4c6939")}},
		}, nil).Times(1)

		result, err := execBatchDescribeVolumes(mockEC2, []string{"vol-0f8a2c4e6b9d1e5787", "vol-0c7e1a5f8b2d4c6939"}, volumeIDBatcher, cache)
		require.NoError(t, err)
		assert.Len(t, result, 2)
		_, exists := cache.Get("vol-0c7e1a5f8b2d4c6939")
		assert.False(t, exists, "vol-0c7e1a5f8b2d4c6939 should be removed from cache after successful retry")
	})

	t.Run("instances: error adds ID to cache", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)

		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(&ec2.DescribeInstancesInput{
			InstanceIds: []string{"i-0c7e1a5f8b2d4c939", "i-0f8a2c4e6b9d1e787"},
		})).Return(nil, errors.New("InvalidInstanceID.NotFound: i-0c7e1a5f8b2d4c939")).Times(1)

		_, err := execBatchDescribeInstances(mockEC2, []string{"i-0f8a2c4e6b9d1e787", "i-0c7e1a5f8b2d4c939"}, cache)
		require.Error(t, err)
		_, exists := cache.Get("i-0c7e1a5f8b2d4c939")
		assert.True(t, exists, "i-0c7e1a5f8b2d4c939 should be cached after error")
	})

	t.Run("instances: cached bad ID retried separately on success", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)
		cache.Set("i-0c7e1a5f8b2d4c939", &struct{}{})

		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(&ec2.DescribeInstancesInput{
			InstanceIds: []string{"i-0f8a2c4e6b9d1e787"},
		})).Return(&ec2.DescribeInstancesOutput{
			Reservations: []types.Reservation{{Instances: []types.Instance{{InstanceId: aws.String("i-0f8a2c4e6b9d1e787")}}}},
		}, nil).Times(1)
		mockEC2.EXPECT().DescribeInstances(testutil.AnyContext(), gomock.Eq(&ec2.DescribeInstancesInput{
			InstanceIds: []string{"i-0c7e1a5f8b2d4c939"},
		})).Return(&ec2.DescribeInstancesOutput{
			Reservations: []types.Reservation{{Instances: []types.Instance{{InstanceId: aws.String("i-0c7e1a5f8b2d4c939")}}}},
		}, nil).Times(1)

		result, err := execBatchDescribeInstances(mockEC2, []string{"i-0f8a2c4e6b9d1e787", "i-0c7e1a5f8b2d4c939"}, cache)
		require.NoError(t, err)
		assert.Len(t, result, 2)
		_, exists := cache.Get("i-0c7e1a5f8b2d4c939")
		assert.False(t, exists, "i-0c7e1a5f8b2d4c939 should be removed from cache after successful retry")
	})

	t.Run("snapshots: error adds ID to cache", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)

		mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), gomock.Eq(&ec2.DescribeSnapshotsInput{
			SnapshotIds: []string{"snap-0c7e1a5f8b2d4c939", "snap-0f8a2c4e6b9d1e787"},
		})).Return(nil, errors.New("InvalidSnapshot.NotFound: snap-0c7e1a5f8b2d4c939")).Times(1)

		_, err := execBatchDescribeSnapshots(mockEC2, []string{"snap-0f8a2c4e6b9d1e787", "snap-0c7e1a5f8b2d4c939"}, snapshotIDBatcher, cache)
		require.Error(t, err)
		_, exists := cache.Get("snap-0c7e1a5f8b2d4c939")
		assert.True(t, exists, "snap-0c7e1a5f8b2d4c939 should be cached after error")
	})

	t.Run("snapshots: cached bad ID retried separately on success", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()
		mockEC2 := NewMockEC2API(mockCtrl)
		cache := expiringcache.New[string, struct{}](cacheForgetDelay)
		cache.Set("snap-0c7e1a5f8b2d4c939", &struct{}{})

		mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), gomock.Eq(&ec2.DescribeSnapshotsInput{
			SnapshotIds: []string{"snap-0f8a2c4e6b9d1e787"},
		})).Return(&ec2.DescribeSnapshotsOutput{
			Snapshots: []types.Snapshot{{SnapshotId: aws.String("snap-0f8a2c4e6b9d1e787")}},
		}, nil).Times(1)
		mockEC2.EXPECT().DescribeSnapshots(testutil.AnyContext(), gomock.Eq(&ec2.DescribeSnapshotsInput{
			SnapshotIds: []string{"snap-0c7e1a5f8b2d4c939"},
		})).Return(&ec2.DescribeSnapshotsOutput{
			Snapshots: []types.Snapshot{{SnapshotId: aws.String("snap-0c7e1a5f8b2d4c939")}},
		}, nil).Times(1)

		result, err := execBatchDescribeSnapshots(mockEC2, []string{"snap-0f8a2c4e6b9d1e787", "snap-0c7e1a5f8b2d4c939"}, snapshotIDBatcher, cache)
		require.NoError(t, err)
		assert.Len(t, result, 2)
		_, exists := cache.Get("snap-0c7e1a5f8b2d4c939")
		assert.False(t, exists, "snap-0c7e1a5f8b2d4c939 should be removed from cache after successful retry")
	})
}

func TestLockSnapshot(t *testing.T) {
	testCases := []struct {
		name      string
		input     *SnapshotLockOptions
		mockError error
		expectErr bool
	}{
		{
			name: "success: API call succeeds",
			input: &SnapshotLockOptions{
				SnapshotId:   aws.String("snap-test-id"),
				LockMode:     types.LockModeGovernance,
				LockDuration: aws.Int32(1),
			},
			mockError: nil,
			expectErr: false,
		},
		{
			name: "fail: AWS API error is propagated",
			input: &SnapshotLockOptions{
				SnapshotId: aws.String("snap-test-id"),
			},
			mockError: errors.New("InvalidSnapshot.NotFound"),
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c := newCloud(mockEC2)

			ctx := context.Background()

			expectedInput := &ec2.LockSnapshotInput{
				SnapshotId:     tc.input.SnapshotId,
				LockMode:       tc.input.LockMode,
				CoolOffPeriod:  tc.input.CoolOffPeriod,
				ExpirationDate: tc.input.ExpirationDate,
				LockDuration:   tc.input.LockDuration,
			}

			if tc.mockError != nil {
				mockEC2.EXPECT().LockSnapshot(ctx, expectedInput).Return(nil, tc.mockError)
			} else {
				mockEC2.EXPECT().LockSnapshot(ctx, expectedInput).Return(&ec2.LockSnapshotOutput{}, nil)
			}

			err := c.LockSnapshot(ctx, tc.input)

			if tc.expectErr {
				require.Error(t, err)
				require.Equal(t, tc.mockError.Error(), err.Error())
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCreateDiskMultiAZ(t *testing.T) {
	t.Parallel()
	configurationType := types.MultiAzConfigurationTypeMultiAz1
	testCases := []struct {
		name              string
		volumeName        string
		diskOptions       *DiskOptions
		expDisk           *Disk
		createZones       []AvailabilityZone
		describedPrimary  AvailabilityZone
		describedStandbys []AvailabilityZone
	}{
		{
			name:       "success: creates volume with MAZ configuration",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:     util.GiBToBytes(1),
				Tags:              map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone:  "us-east-1a",
				ConfigurationType: &configurationType,
				TopologyZones: []AvailabilityZone{
					{Name: "us-east-1a"},
					{Name: "us-east-1b"},
				},
			},
			expDisk: &Disk{
				VolumeID:         "vol-test",
				CapacityGiB:      1,
				AvailabilityZone: "us-east-1a",
				StandbyZones:     []AvailabilityZone{{Name: "us-east-1b"}},
			},
		},
		{
			name:       "success: supports AZ IDs",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:      util.GiBToBytes(1),
				Tags:               map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZoneID: "use1-az4",
				ConfigurationType:  &configurationType,
				TopologyZones: []AvailabilityZone{
					{ID: "use1-az4"},
					{ID: "use1-az6"},
				},
			},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   "us-east-1c",
				AvailabilityZoneID: "use1-az4",
				StandbyZones:       []AvailabilityZone{{Name: "us-east-1d"}},
			},
			createZones:      []AvailabilityZone{{ID: "use1-az6"}},
			describedPrimary: AvailabilityZone{Name: "us-east-1c", ID: "use1-az4"},
			describedStandbys: []AvailabilityZone{
				{Name: "us-east-1d", ID: "use1-az6"},
			},
		},
		{
			name:       "success: returns the current active zone",
			volumeName: "vol-test-name",
			diskOptions: &DiskOptions{
				CapacityBytes:     util.GiBToBytes(1),
				Tags:              map[string]string{VolumeNameTagKey: "vol-test", AwsEbsDriverTagKey: "true"},
				AvailabilityZone:  "us-east-1a",
				ConfigurationType: &configurationType,
				TopologyZones: []AvailabilityZone{
					{Name: "us-east-1a"},
					{Name: "us-east-1b"},
				},
			},
			expDisk: &Disk{
				VolumeID:           "vol-test",
				CapacityGiB:        1,
				AvailabilityZone:   "us-east-1b",
				AvailabilityZoneID: "use1-az2",
				StandbyZones:       []AvailabilityZone{{Name: "us-east-1a"}},
			},
			createZones:      []AvailabilityZone{{Name: "us-east-1b"}},
			describedPrimary: AvailabilityZone{Name: "us-east-1b", ID: "use1-az2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c, ok := newCloud(mockEC2).(*cloud)
			require.True(t, ok)
			ctx := t.Context()
			createZones := tc.createZones
			if createZones == nil {
				createZones = tc.expDisk.StandbyZones
			}

			mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
				func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
					if input.DryRun != nil && *input.DryRun {
						return nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")
					}
					assert.Equal(t, tc.diskOptions.AvailabilityZone, aws.ToString(input.AvailabilityZone))
					assert.Equal(t, tc.diskOptions.AvailabilityZoneID, aws.ToString(input.AvailabilityZoneId))
					require.NotNil(t, input.MultiAvailabilityZoneConfiguration)
					assert.Equal(t, *tc.diskOptions.ConfigurationType, input.MultiAvailabilityZoneConfiguration.ConfigurationType)
					require.Len(t, input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones, len(createZones))
					for i, zone := range createZones {
						assert.Equal(t, zone.Name, aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[i].AvailabilityZone))
						assert.Equal(t, zone.ID, aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[i].AvailabilityZoneId))
					}
					return &ec2.CreateVolumeOutput{
						VolumeId:         aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
						Size:             aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
						AvailabilityZone: aws.String(tc.diskOptions.AvailabilityZone),
					}, nil
				}).MinTimes(1)

			describedStandbys := tc.describedStandbys
			if describedStandbys == nil {
				describedStandbys = tc.expDisk.StandbyZones
			}
			standbyAZs := make([]types.StandbyVolumeAvailabilityZone, 0, len(describedStandbys))
			for _, zone := range describedStandbys {
				standbyAZs = append(standbyAZs, types.StandbyVolumeAvailabilityZone{
					AvailabilityZone:   aws.String(zone.Name),
					AvailabilityZoneId: aws.String(zone.ID),
				})
			}
			describedPrimary := tc.describedPrimary
			if describedPrimary.Name == "" && describedPrimary.ID == "" {
				describedPrimary = AvailabilityZone{Name: tc.expDisk.AvailabilityZone, ID: tc.expDisk.AvailabilityZoneID}
			}

			mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), testutil.EC2Input(&ec2.DescribeVolumesInput{})).Return(&ec2.DescribeVolumesOutput{
				Volumes: []types.Volume{
					{
						VolumeId:           aws.String(tc.diskOptions.Tags[VolumeNameTagKey]),
						Size:               aws.Int32(util.BytesToGiB(tc.diskOptions.CapacityBytes)),
						State:              types.VolumeStateAvailable,
						AvailabilityZone:   aws.String(describedPrimary.Name),
						AvailabilityZoneId: aws.String(describedPrimary.ID),
						MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
							ConfigurationType:        types.MultiAzConfigurationTypeMultiAz1,
							StandbyAvailabilityZones: standbyAZs,
						},
					},
				},
			}, nil).AnyTimes()
			disk, err := c.CreateDisk(ctx, tc.volumeName, tc.diskOptions)
			require.NoError(t, err)
			assert.Equal(t, tc.expDisk.VolumeID, disk.VolumeID)
			assert.Equal(t, tc.expDisk.CapacityGiB, disk.CapacityGiB)
			assert.Equal(t, tc.expDisk.AvailabilityZone, disk.AvailabilityZone)
			assert.Equal(t, tc.expDisk.AvailabilityZoneID, disk.AvailabilityZoneID)
			assert.Equal(t, tc.expDisk.StandbyZones, disk.StandbyZones)

			mockCtrl.Finish()
		})
	}
}

func TestCreateDiskMultiAZRequiresZones(t *testing.T) {
	t.Parallel()

	configurationType := types.MultiAzConfigurationTypeMultiAz1
	tests := []struct {
		name          string
		primaryZone   string
		expectedError error
	}{
		{
			name:          "missing primary",
			expectedError: ErrInvalidArgument,
		},
		{
			name:          "missing standby topology",
			primaryZone:   "us-east-1a",
			expectedError: ErrNotEnoughStandbyZones,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, ok := newCloud(NewMockEC2API(gomock.NewController(t))).(*cloud)
			require.True(t, ok)
			_, err := c.CreateDisk(t.Context(), "volume-name", &DiskOptions{
				CapacityBytes:     util.GiBToBytes(1),
				AvailabilityZone:  tc.primaryZone,
				ConfigurationType: &configurationType,
			})
			require.ErrorIs(t, err, tc.expectedError)
		})
	}
}

func TestCreateDiskInvalidParameter(t *testing.T) {
	t.Parallel()

	mockEC2 := NewMockEC2API(gomock.NewController(t))
	mockEC2.EXPECT().CreateVolume(testutil.AnyContext(), testutil.EC2Input(&ec2.CreateVolumeInput{}), testutil.EC2Options()).DoAndReturn(
		func(_ context.Context, input *ec2.CreateVolumeInput, _ ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error) {
			if input.DryRun != nil && *input.DryRun {
				return nil, errors.New("Volume iops of 2147483647 is too high; maximum is 16000.")
			}
			return nil, &smithy.GenericAPIError{
				Code:    "InvalidParameterValue",
				Message: "invalid parameter",
			}
		},
	).MinTimes(1)

	c := newCloud(mockEC2)
	_, err := c.CreateDisk(t.Context(), "volume-name", &DiskOptions{
		CapacityBytes:    util.GiBToBytes(1),
		AvailabilityZone: defaultZone,
	})
	require.ErrorIs(t, err, ErrInvalidArgument)
}

func TestSetMultiAZConfiguration(t *testing.T) {
	t.Parallel()
	configurationType := types.MultiAzConfigurationType("test-configuration")
	input := &ec2.CreateVolumeInput{}

	setMultiAZConfiguration(input, &configurationType, []AvailabilityZone{{Name: "us-east-1b", ID: "use1-az2"}})

	require.NotNil(t, input.MultiAvailabilityZoneConfiguration)
	assert.Equal(t, configurationType, input.MultiAvailabilityZoneConfiguration.ConfigurationType)
	require.Len(t, input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones, 1)
	assert.Equal(t, "us-east-1b", aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZone))
	assert.Equal(t, "use1-az2", aws.ToString(input.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZoneId))
}

func TestSelectStandbyZones(t *testing.T) {
	t.Parallel()

	t.Run("selects lowest latency and caches it", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
				require.Len(t, input.DataQueries, 2)
				return &ec2.GetAwsNetworkPerformanceDataOutput{
					DataResponses: []types.DataResponse{
						{Id: aws.String("0"), MetricPoints: []types.MetricPoint{{Value: aws.Float32(2)}}},
						{Id: aws.String("1"), MetricPoints: []types.MetricPoint{{Value: aws.Float32(1)}}},
					},
				}, nil
			})

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		primary := AvailabilityZone{ID: "use1-az4"}
		zones := []AvailabilityZone{
			primary,
			{ID: "use1-az6"},
			{ID: "use1-az2"},
			{ID: "use1-az6"},
		}

		selected, err := c.selectStandbyZones(t.Context(), "volume-name", primary, zones, 1)
		require.NoError(t, err)
		assert.Equal(t, primary, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az2"}}, selected.standbyZones)

		selected.standbyZones[0] = AvailabilityZone{ID: "changed"}
		selected, err = c.selectStandbyZones(t.Context(), "volume-name", primary, []AvailabilityZone{{ID: "use1-az2"}, {ID: "use1-az8"}}, 1)
		require.NoError(t, err)
		assert.Equal(t, primary, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az2"}}, selected.standbyZones)

		selected, err = c.selectStandbyZones(t.Context(), "other-volume", primary, []AvailabilityZone{{ID: "use1-az8"}}, 1)
		require.NoError(t, err)
		assert.Equal(t, primary, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az8"}}, selected.standbyZones)

		selected, err = c.selectStandbyZones(t.Context(), "volume-name", AvailabilityZone{ID: "use1-az6"}, []AvailabilityZone{{ID: "use1-az2"}, {ID: "use1-az8"}}, 1)
		require.NoError(t, err)
		assert.Equal(t, AvailabilityZone{ID: "use1-az6"}, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az2"}}, selected.standbyZones)

		selected, err = c.selectStandbyZones(t.Context(), "volume-name", AvailabilityZone{ID: "use1-az2"}, []AvailabilityZone{{ID: "use1-az2"}, {ID: "use1-az8"}}, 1)
		require.NoError(t, err)
		assert.Equal(t, AvailabilityZone{ID: "use1-az2"}, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az8"}}, selected.standbyZones)
	})

	t.Run("returns an error when too few zones are available", func(t *testing.T) {
		t.Parallel()

		c, ok := newCloud(NewMockEC2API(gomock.NewController(t))).(*cloud)
		require.True(t, ok)
		_, err := c.selectStandbyZones(t.Context(), "volume-name", AvailabilityZone{Name: "us-east-1a"}, []AvailabilityZone{{Name: "us-east-1a"}}, 1)
		require.ErrorIs(t, err, ErrNotEnoughStandbyZones)
	})

	t.Run("returns a latency lookup error", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).Return(nil, errors.New("API error"))
		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)

		_, err := c.selectStandbyZones(
			t.Context(),
			"volume-name",
			AvailabilityZone{ID: "use1-az4"},
			[]AvailabilityZone{{ID: "use1-az6"}, {ID: "use1-az2"}},
			1,
		)
		require.ErrorIs(t, err, ErrStandbyZoneSelection)
	})

	t.Run("supports multiple standby zones", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).Return(&ec2.GetAwsNetworkPerformanceDataOutput{
			DataResponses: []types.DataResponse{
				{Id: aws.String("0"), MetricPoints: []types.MetricPoint{{Value: aws.Float32(3)}}},
				{Id: aws.String("1"), MetricPoints: []types.MetricPoint{{Value: aws.Float32(2)}}},
				{Id: aws.String("2"), MetricPoints: []types.MetricPoint{{Value: aws.Float32(1)}}},
			},
		}, nil)
		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)

		selected, err := c.selectStandbyZones(
			t.Context(),
			"volume-name",
			AvailabilityZone{ID: "use1-az4"},
			[]AvailabilityZone{{ID: "use1-az6"}, {ID: "use1-az2"}, {ID: "use1-az8"}},
			2,
		)
		require.NoError(t, err)
		assert.Equal(t, AvailabilityZone{ID: "use1-az4"}, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az2"}, {ID: "use1-az8"}}, selected.standbyZones)
	})

	t.Run("deduplicates mixed AZ names and IDs", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), &ec2.DescribeAvailabilityZonesInput{
			ZoneNames: []string{"us-east-1a"},
		}).Return(&ec2.DescribeAvailabilityZonesOutput{
			AvailabilityZones: []types.AvailabilityZone{
				{ZoneName: aws.String("us-east-1a"), ZoneId: aws.String("use1-az1")},
			},
		}, nil)
		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)

		selected, err := c.selectStandbyZones(
			t.Context(),
			"volume-name",
			AvailabilityZone{Name: "us-east-1a"},
			[]AvailabilityZone{{Name: "us-east-1a"}, {ID: "use1-az1"}, {ID: "use1-az2"}},
			1,
		)
		require.NoError(t, err)
		assert.Equal(t, AvailabilityZone{ID: "use1-az1"}, selected.primary)
		assert.Equal(t, []AvailabilityZone{{ID: "use1-az2"}}, selected.standbyZones)
	})

	t.Run("preserves conflicting AZ name and ID for API validation", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), &ec2.DescribeAvailabilityZonesInput{
			ZoneNames: []string{"us-east-1a"},
		}).Return(&ec2.DescribeAvailabilityZonesOutput{
			AvailabilityZones: []types.AvailabilityZone{
				{ZoneName: aws.String("us-east-1a"), ZoneId: aws.String("use1-az1")},
			},
		}, nil)
		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)

		conflicting := AvailabilityZone{Name: "us-east-1c", ID: "use1-az2"}
		selected, err := c.selectStandbyZones(
			t.Context(),
			"volume-name",
			AvailabilityZone{Name: "us-east-1a"},
			[]AvailabilityZone{{Name: "us-east-1a"}, conflicting, {ID: "use1-az2"}},
			1,
		)
		require.NoError(t, err)
		assert.Equal(t, AvailabilityZone{ID: "use1-az1"}, selected.primary)
		assert.Equal(t, []AvailabilityZone{conflicting}, selected.standbyZones)
	})
}

func TestFailoverVolume(t *testing.T) {
	t.Parallel()

	volume := func(activeAZ string, standbys ...types.StandbyVolumeAvailabilityZone) *types.Volume {
		return &types.Volume{
			VolumeId:         aws.String("vol-test-1234"),
			AvailabilityZone: aws.String(activeAZ),
			MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
				ConfigurationType:        types.MultiAzConfigurationTypeMultiAz1,
				StandbyAvailabilityZones: standbys,
			},
		}
	}

	testCases := []struct {
		name     string
		volume   *types.Volume
		targetAZ string
		mockFunc func(*MockEC2API)
		expErr   string
		expErrIs error
	}{
		{
			name: "success: failover completes with AZ names",
			volume: volume(
				"us-east-1a",
				types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")},
			),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(&ec2.FailoverVolumesOutput{}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(nil, errors.New("temporary DescribeVolumes error")),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")})}}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1b", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1a")})}}, nil),
				)
			},
		},
		{
			name:     "fail: target AZ is not a standby",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1c")}),
			targetAZ: "us-east-1b",
			expErr:   "invalid argument: AZ us-east-1b is not a standby AZ for volume vol-test-1234",
			expErrIs: ErrInvalidArgument,
		},
		{
			name:     "fail: FailoverVolumes API returns error",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
						Code:    "InvalidParameterValue",
						Message: "FailoverVolumes API error",
					}),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")})}}, nil),
				)
			},
			expErr:   "invalid argument: could not failover volume vol-test-1234 to AZ us-east-1b: api error InvalidParameterValue: FailoverVolumes API error",
			expErrIs: ErrInvalidArgument,
		},
		{
			name:     "success: retryable API error reconciles completed failover",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
						Code:    "RequestLimitExceeded",
						Message: "request throttled",
					}),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1b", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1a")})}}, nil),
				)
			},
		},
		{
			name:     "success: failover already in progress",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
						Code:    "IncorrectState",
						Message: "failover in progress",
					}),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1b", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1a")})}}, nil),
				)
			},
		},
		{
			name:     "fail: IncorrectState remains after short confirmation",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
						Code:    "IncorrectState",
						Message: "source AZ is no longer active",
					}),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")})}}, nil).Times(2),
				)
			},
			expErr: "could not failover volume vol-test-1234 to AZ us-east-1b: api error IncorrectState: source AZ is no longer active",
		},
		{
			name:     "fail: ambiguous API error cannot be reconciled",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, errors.New("request failed")),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(nil, &smithy.GenericAPIError{
						Code:    "InvalidVolume.NotFound",
						Message: "volume not found",
					}),
				)
			},
			expErr:   "could not confirm failover of volume vol-test-1234 to AZ us-east-1b after API error request failed: resource was not found: volume \"vol-test-1234\"",
			expErrIs: ErrNotFound,
		},
		{
			name:     "fail: FailoverVolumes reports missing volume",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(nil, &smithy.GenericAPIError{
						Code:    "InvalidVolume.NotFound",
						Message: "volume not found",
					}),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(nil, &smithy.GenericAPIError{
						Code:    "InvalidVolume.NotFound",
						Message: "volume not found",
					}),
				)
			},
			expErr:   "resource was not found: volume \"vol-test-1234\"",
			expErrIs: ErrNotFound,
		},
		{
			name:     "fail: volume disappears while waiting",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(&ec2.FailoverVolumesOutput{}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(nil, &smithy.GenericAPIError{
						Code:    "InvalidVolume.NotFound",
						Message: "volume not found",
					}),
				)
			},
			expErr:   "failed waiting for failover of volume vol-test-1234 to AZ us-east-1b: resource was not found: volume \"vol-test-1234\"",
			expErrIs: ErrNotFound,
		},
		{
			name:     "fail: permanent DescribeVolumes error while waiting",
			volume:   volume("us-east-1a", types.StandbyVolumeAvailabilityZone{AvailabilityZone: aws.String("us-east-1b")}),
			targetAZ: "us-east-1b",
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(&ec2.FailoverVolumesOutput{}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(nil, &smithy.GenericAPIError{
						Code:    "UnauthorizedOperation",
						Message: "not authorized",
						Fault:   smithy.FaultClient,
					}),
				)
			},
			expErr: "failed waiting for failover of volume vol-test-1234 to AZ us-east-1b: api error UnauthorizedOperation: not authorized",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			c, ok := newCloud(mockEC2).(*cloud)
			require.True(t, ok)

			if tc.mockFunc != nil {
				tc.mockFunc(mockEC2)
			}
			err := c.failoverVolume(t.Context(), tc.volume, tc.targetAZ)
			if tc.expErr != "" {
				require.EqualError(t, err, tc.expErr)
			} else {
				require.NoError(t, err)
			}
			if tc.expErrIs != nil {
				require.ErrorIs(t, err, tc.expErrIs)
			}

			mockCtrl.Finish()
		})
	}
}

func TestFailoverVolumeNotReadyDoesNotWait(t *testing.T) {
	t.Parallel()

	mockEC2 := NewMockEC2API(gomock.NewController(t))
	c, ok := newCloud(mockEC2).(*cloud)
	require.True(t, ok)

	volume := &types.Volume{
		VolumeId:         aws.String("vol-test-1234"),
		AvailabilityZone: aws.String("us-east-1a"),
		MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
			ConfigurationType: types.MultiAzConfigurationTypeMultiAz1,
			StandbyAvailabilityZones: []types.StandbyVolumeAvailabilityZone{
				{AvailabilityZone: aws.String("us-east-1b")},
			},
		},
	}
	apiErr := &smithy.GenericAPIError{Code: "FailoverNotReady", Message: "failover not ready", Fault: smithy.FaultServer}
	failoverErr := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable}},
		Err:      apiErr,
	}
	require.True(t, c.rm.failoverVolumeRetryer.IsErrorRetryable(failoverErr))

	mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
		VolumeId:                     aws.String("vol-test-1234"),
		SourceActiveAvailabilityZone: aws.String("us-east-1a"),
	}), testutil.EC2Options()).Return(nil, failoverErr)
	mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
		VolumeIds: []string{"vol-test-1234"},
	})).Return(&ec2.DescribeVolumesOutput{Volumes: []types.Volume{*volume}}, nil).Times(1)

	err := c.failoverVolume(t.Context(), volume, "us-east-1b")
	require.ErrorIs(t, err, apiErr)
	require.ErrorContains(t, err, "could not failover volume vol-test-1234 to AZ us-east-1b")
}

func TestAvailabilityZonesMatch(t *testing.T) {
	testCases := []struct {
		name                 string
		firstAZ, firstAZID   string
		secondAZ, secondAZID string
		expected             bool
	}{
		{
			name:     "same name",
			firstAZ:  "us-east-1a",
			secondAZ: "us-east-1a",
			expected: true,
		},
		{
			name:       "same ID",
			firstAZID:  "use1-az1",
			secondAZID: "use1-az1",
			expected:   true,
		},
		{
			name:       "matching name with conflicting IDs",
			firstAZ:    "us-east-1a",
			firstAZID:  "use1-az1",
			secondAZ:   "us-east-1a",
			secondAZID: "use1-az2",
		},
		{
			name:       "matching ID with conflicting names",
			firstAZ:    "us-east-1a",
			firstAZID:  "use1-az1",
			secondAZ:   "us-east-1b",
			secondAZID: "use1-az1",
		},
		{
			name:     "different zones",
			firstAZ:  "us-east-1a",
			secondAZ: "us-east-1b",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, availabilityZonesMatch(tc.firstAZ, tc.firstAZID, tc.secondAZ, tc.secondAZID))
		})
	}
}

func TestGetInterAZLatency(t *testing.T) {
	t.Parallel()

	sourceAZ := AvailabilityZone{ID: "use1-az4"}
	destinationAZs := []AvailabilityZone{{ID: "use1-az6"}, {ID: "use1-az2"}}
	validateInput := func(t *testing.T, input *ec2.GetAwsNetworkPerformanceDataInput) {
		t.Helper()
		require.Equal(t, []types.DataQuery{
			{
				Id:          aws.String("0"),
				Source:      aws.String("use1-az4"),
				Destination: aws.String("use1-az6"),
				Metric:      types.MetricTypeAggregateLatency,
				Period:      types.PeriodTypeFiveMinutes,
				Statistic:   types.StatisticTypeP50,
			},
			{
				Id:          aws.String("1"),
				Source:      aws.String("use1-az4"),
				Destination: aws.String("use1-az2"),
				Metric:      types.MetricTypeAggregateLatency,
				Period:      types.PeriodTypeFiveMinutes,
				Statistic:   types.StatisticTypeP50,
			},
		}, input.DataQueries)
		require.NotNil(t, input.StartTime)
		require.NotNil(t, input.EndTime)
		assert.Equal(t, 30*time.Minute, input.EndTime.Sub(*input.StartTime))
		assert.Equal(t, input.EndTime.Truncate(5*time.Minute), *input.EndTime)
		assert.False(t, input.EndTime.After(time.Now().UTC()))
	}

	t.Run("maps responses by query ID", func(t *testing.T) {
		t.Parallel()

		older := time.Date(2026, time.September, 17, 18, 0, 0, 0, time.UTC)
		newer := older.Add(5 * time.Minute)
		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
				validateInput(t, input)
				return &ec2.GetAwsNetworkPerformanceDataOutput{
					DataResponses: []types.DataResponse{
						{
							Id:          aws.String("0"),
							Destination: aws.String("unexpected"),
							MetricPoints: []types.MetricPoint{
								{EndDate: &newer, Value: ptr.Float32(1.25)},
								{EndDate: &older, Value: ptr.Float32(9.5)},
							},
						},
						{
							Id: aws.String("unexpected"),
							MetricPoints: []types.MetricPoint{
								{Value: ptr.Float32(9.5)},
							},
						},
						{
							Id: aws.String("1"),
							MetricPoints: []types.MetricPoint{
								{Value: ptr.Float32(2.5)},
							},
						},
					},
				}, nil
			})

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		result, err := c.getInterAZLatency(t.Context(), sourceAZ, destinationAZs)
		require.NoError(t, err)
		assert.Equal(t, map[AvailabilityZone]float32{
			{ID: "use1-az6"}: 1.25,
			{ID: "use1-az2"}: 2.5,
		}, result)
	})

	t.Run("follows pagination", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		gomock.InOrder(
			mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
				func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
					validateInput(t, input)
					assert.Nil(t, input.NextToken)
					return &ec2.GetAwsNetworkPerformanceDataOutput{
						DataResponses: []types.DataResponse{{
							Id:           aws.String("0"),
							MetricPoints: []types.MetricPoint{{Value: ptr.Float32(1.25)}},
						}},
						NextToken: aws.String("next"),
					}, nil
				}),
			mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
				func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
					validateInput(t, input)
					assert.Equal(t, "next", aws.ToString(input.NextToken))
					return &ec2.GetAwsNetworkPerformanceDataOutput{
						DataResponses: []types.DataResponse{{
							Id:           aws.String("1"),
							MetricPoints: []types.MetricPoint{{Value: ptr.Float32(2.5)}},
						}},
					}, nil
				}),
		)

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		result, err := c.getInterAZLatency(t.Context(), sourceAZ, destinationAZs)
		require.NoError(t, err)
		assert.Equal(t, map[AvailabilityZone]float32{
			{ID: "use1-az6"}: 1.25,
			{ID: "use1-az2"}: 2.5,
		}, result)
	})

	t.Run("returns API error", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
				validateInput(t, input)
				return nil, errors.New("API error")
			})

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		_, err := c.getInterAZLatency(t.Context(), sourceAZ, destinationAZs)
		require.EqualError(t, err, "could not get network performance data: API error")
	})

	t.Run("rejects missing latency", func(t *testing.T) {
		t.Parallel()

		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
				validateInput(t, input)
				return &ec2.GetAwsNetworkPerformanceDataOutput{
					DataResponses: []types.DataResponse{
						{
							Id: aws.String("0"),
							MetricPoints: []types.MetricPoint{
								{Value: ptr.Float32(1.25)},
							},
						},
					},
				}, nil
			})

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		_, err := c.getInterAZLatency(t.Context(), sourceAZ, destinationAZs)
		require.EqualError(t, err, "network performance response has no latency for availability zones: use1-az2")
	})

	t.Run("resolves availability zone names", func(t *testing.T) {
		t.Parallel()

		source := AvailabilityZone{Name: "us-east-1c"}
		destinations := []AvailabilityZone{{Name: "us-east-1d"}}
		mockCtrl := gomock.NewController(t)
		mockEC2 := NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().DescribeAvailabilityZones(testutil.AnyContext(), gomock.Eq(&ec2.DescribeAvailabilityZonesInput{
			ZoneNames: []string{"us-east-1c", "us-east-1d"},
		})).Return(&ec2.DescribeAvailabilityZonesOutput{
			AvailabilityZones: []types.AvailabilityZone{
				{ZoneId: aws.String("use1-az4"), ZoneName: aws.String("us-east-1c")},
				{ZoneId: aws.String("use1-az6"), ZoneName: aws.String("us-east-1d")},
			},
		}, nil)
		mockEC2.EXPECT().GetAwsNetworkPerformanceData(testutil.AnyContext(), testutil.OfType(&ec2.GetAwsNetworkPerformanceDataInput{}), testutil.EC2Options()).DoAndReturn(
			func(_ context.Context, input *ec2.GetAwsNetworkPerformanceDataInput, _ ...func(*ec2.Options)) (*ec2.GetAwsNetworkPerformanceDataOutput, error) {
				require.Len(t, input.DataQueries, 1)
				assert.Equal(t, "use1-az4", aws.ToString(input.DataQueries[0].Source))
				assert.Equal(t, "use1-az6", aws.ToString(input.DataQueries[0].Destination))
				require.NotNil(t, input.StartTime)
				require.NotNil(t, input.EndTime)
				return &ec2.GetAwsNetworkPerformanceDataOutput{
					DataResponses: []types.DataResponse{
						{
							Id: aws.String("0"),
							MetricPoints: []types.MetricPoint{
								{Value: ptr.Float32(1.25)},
							},
						},
					},
				}, nil
			})

		c, ok := newCloud(mockEC2).(*cloud)
		require.True(t, ok)
		result, err := c.getInterAZLatency(t.Context(), source, destinations)
		require.NoError(t, err)
		assert.Equal(t, map[AvailabilityZone]float32{{Name: "us-east-1d"}: 1.25}, result)
	})
}

func TestFailoverIfNeededValidation(t *testing.T) {
	t.Parallel()

	mazVolume := func(activeAZ string) *types.Volume {
		return &types.Volume{
			VolumeId:         aws.String("vol-test-1234"),
			AvailabilityZone: aws.String(activeAZ),
			MultiAvailabilityZoneConfiguration: &types.MultiAvailabilityZoneVolumeConfiguration{
				ConfigurationType: types.MultiAzConfigurationTypeMultiAz1,
				StandbyAvailabilityZones: []types.StandbyVolumeAvailabilityZone{
					{AvailabilityZone: aws.String("us-east-1b")},
				},
			},
		}
	}

	testCases := []struct {
		name     string
		volume   *types.Volume
		instance *types.Instance
		mockFunc func(*MockEC2API)
		expErr   string
	}{
		{
			name:     "success: target is active AZ",
			volume:   mazVolume("us-east-1a"),
			instance: &types.Instance{Placement: &types.Placement{AvailabilityZone: aws.String("us-east-1a")}},
		},
		{
			name:   "success: target is standby AZ",
			volume: mazVolume("us-east-1a"),
			instance: &types.Instance{
				InstanceId: aws.String("i-test"),
				Placement:  &types.Placement{AvailabilityZone: aws.String("us-east-1b")},
			},
			mockFunc: func(mockEC2 *MockEC2API) {
				gomock.InOrder(
					mockEC2.EXPECT().FailoverVolumes(testutil.AnyContext(), gomock.Eq(&ec2.FailoverVolumesInput{
						VolumeId:                     aws.String("vol-test-1234"),
						SourceActiveAvailabilityZone: aws.String("us-east-1a"),
					}), testutil.EC2Options()).Return(&ec2.FailoverVolumesOutput{
						VolumeFailovers: []types.VolumeFailoverInfo{
							{
								VolumeId:                     aws.String("vol-test-1234"),
								TargetActiveAvailabilityZone: aws.String("us-east-1b"),
							},
						},
					}, nil),
					mockEC2.EXPECT().DescribeVolumes(testutil.AnyContext(), gomock.Eq(&ec2.DescribeVolumesInput{
						VolumeIds: []string{"vol-test-1234"},
					})).Return(&ec2.DescribeVolumesOutput{
						Volumes: []types.Volume{*mazVolume("us-east-1b")},
					}, nil),
				)
			},
		},
		{
			name:   "fail: instance placement missing",
			volume: mazVolume("us-east-1a"),
			expErr: "could not determine availability zone of target instance for volume \"vol-test-1234\"",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			mockEC2 := NewMockEC2API(mockCtrl)
			if tc.mockFunc != nil {
				tc.mockFunc(mockEC2)
			}

			c, ok := newCloud(mockEC2).(*cloud)
			require.True(t, ok)
			err := c.failoverIfNeeded(t.Context(), tc.volume, tc.instance)
			if tc.expErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.expErr)
		})
	}
}
