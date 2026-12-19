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

package driver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/google/go-cmp/cmp"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/cloud"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/driver/internal"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/expiringcache"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/plugin"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/testutil"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
)

const (
	expZone       = "us-west-2b"
	expZoneID     = "usw2-az2"
	expInstanceID = "i-123456789abcdef01"
	expDevicePath = "/dev/xvda"

	testOutpostARN  = "arn:aws:outposts:us-west-2:111111111111:outpost/op-0aaa000a0aaaa00a0"
	testSourceVolID = "source-volume-id"
)

func TestCreateVolume(t *testing.T) {
	stdVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}
	invalidVolCap := []*csi.VolumeCapability{
		{
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
			},
		},
	}
	multiAttachVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		},
	}
	invalidMultiAttachVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		},
	}
	stdVolSize := int64(5 * 1024 * 1024 * 1024)
	stdCapRange := &csi.CapacityRange{RequiredBytes: stdVolSize}
	stdParams := map[string]string{}
	rawOutpostArn := testOutpostARN
	strippedOutpostArn, _ := arn.Parse(strings.ReplaceAll(rawOutpostArn, "outpost/", ""))

	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success outposts",
			testFunc: func(t *testing.T) {
				t.Helper()
				outpostArn := strippedOutpostArn
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         map[string]string{},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{
									WellKnownZoneTopologyKey: expZone,
									AwsAccountIDKey:          outpostArn.AccountID,
									AwsOutpostIDKey:          outpostArn.Resource,
									AwsRegionKey:             outpostArn.Region,
									AwsPartitionKey:          outpostArn.Partition,
								},
							},
						},
					},
				}
				expectedSegments := map[string]string{
					WellKnownZoneTopologyKey: expZone,
					AwsAccountIDKey:          outpostArn.AccountID,
					AwsOutpostIDKey:          outpostArn.Resource,
					AwsRegionKey:             outpostArn.Region,
					AwsPartitionKey:          outpostArn.Partition,
				}
				if p := plugin.GetPlugin(); p != nil {
					maps.Copy(expectedSegments, p.GetDiskTopologySegments())
				}
				expVol := &csi.Volume{
					CapacityBytes: stdVolSize,
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
					AccessibleTopology: []*csi.Topology{
						{
							Segments: expectedSegments,
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					OutpostArn:       outpostArn.String(),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					OutpostArn:       testOutpostARN,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}

				if expVol.GetAccessibleTopology() != nil {
					if !reflect.DeepEqual(expVol.GetAccessibleTopology(), vol.GetAccessibleTopology()) {
						t.Fatalf("Expected AccessibleTopology to be %+v, got: %+v", expVol.GetAccessibleTopology(), vol.GetAccessibleTopology())
					}
				}
			},
		},
		{
			name: "clone success KMS key id",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						EncryptedKey: "true",
						KmsKeyIDKey:  "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SourceVolumeID:   testSourceVolID,
					KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
				}

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
					KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					OutpostArn:       mockSourceDisk.OutpostArn,
					Encrypted:        aws.Bool(true),
					KmsKeyID:         req.GetParameters()[KmsKeyIDKey],
					SourceVolumeID:   req.GetVolumeContentSource().GetVolume().GetVolumeId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq("volume-id")).Return(mockSourceDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				rsp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				sourceVolumeID := ""
				if rsp.GetVolume() != nil && rsp.GetVolume().GetContentSource() != nil && rsp.GetVolume().GetContentSource().GetVolume() != nil {
					sourceVolumeID = rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId()
				}
				if rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId() != testSourceVolID {
					t.Errorf("Unexpected source volume: %q", sourceVolumeID)
				}
			},
		},
		{
			name: "clone success",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SourceVolumeID:   testSourceVolID,
				}

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					OutpostArn:       mockSourceDisk.OutpostArn,
					SourceVolumeID:   req.GetVolumeContentSource().GetVolume().GetVolumeId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq(req.GetVolumeContentSource().GetVolume().GetVolumeId())).Return(mockSourceDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				rsp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				sourceVolumeID := ""
				if rsp.GetVolume() != nil && rsp.GetVolume().GetContentSource() != nil && rsp.GetVolume().GetContentSource().GetVolume() != nil {
					sourceVolumeID = rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId()
				}
				if rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId() != testSourceVolID {
					t.Errorf("Unexpected source volume: %q", sourceVolumeID)
				}
			},
		},
		{
			name: "clone success AZ and ARN",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					AccessibilityRequirements: &csi.TopologyRequirement{
						Preferred: []*csi.Topology{{}},
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{
									ZoneTopologyKey:          expZone,
									WellKnownZoneTopologyKey: expZone,
									AwsAccountIDKey:          "222222222222",
									AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
									AwsRegionKey:             "us-west-2",
									AwsPartitionKey:          "aws",
								},
							},
						},
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SourceVolumeID:   testSourceVolID,
				}

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
					SourceVolumeID:   req.GetVolumeContentSource().GetVolume().GetVolumeId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq("volume-id")).Return(mockSourceDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				rsp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				sourceVolumeID := ""
				if rsp.GetVolume() != nil && rsp.GetVolume().GetContentSource() != nil && rsp.GetVolume().GetContentSource().GetVolume() != nil {
					sourceVolumeID = rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId()
				}
				if rsp.GetVolume().GetContentSource().GetVolume().GetVolumeId() != testSourceVolID {
					t.Errorf("Unexpected source volume: %q", sourceVolumeID)
				}
			},
		},
		{
			name: "clone fail: different AZ than source",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					AccessibilityRequirements: &csi.TopologyRequirement{
						Preferred: []*csi.Topology{{}},
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{ZoneTopologyKey: "us-west-1c", WellKnownZoneTopologyKey: "us-west-1b"},
							},
						},
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: "us-east-1a",
					OutpostArn:       "arn:aws:outposts:us-east-1:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq("volume-id")).Return(mockSourceDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateVolume(ctx, req)
				if status.Code(err) != codes.ResourceExhausted {
					t.Fatalf("failed expected ResourceExhausted error but got %v", err)
				}
			},
		},
		{
			name: "clone fail: correct AZ different outpost",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					AccessibilityRequirements: &csi.TopologyRequirement{
						Preferred: []*csi.Topology{{}},
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{
									ZoneTopologyKey:          expZone,
									WellKnownZoneTopologyKey: expZone,
									AwsAccountIDKey:          "222222222222",
									AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
									AwsRegionKey:             "us-west-2",
									AwsPartitionKey:          "diff",
								},
							},
						},
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-east-1:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq("volume-id")).Return(mockSourceDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateVolume(ctx, req)
				if status.Code(err) != codes.ResourceExhausted {
					t.Fatalf("failed expected ResourceExhausted error but got %v", err)
				}
			},
		},
		{
			name: "clone success: different KMS key than source",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						EncryptedKey: "true",
						KmsKeyIDKey:  "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SourceVolumeID:   testSourceVolID,
					KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
				}

				mockSourceDisk := &cloud.Disk{
					VolumeID:         testSourceVolID,
					AvailabilityZone: expZone,
					OutpostArn:       "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
					KmsKeyID:         "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cddiff",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					OutpostArn:       mockSourceDisk.OutpostArn,
					Encrypted:        aws.Bool(true),
					KmsKeyID:         req.GetParameters()[KmsKeyIDKey],
					SourceVolumeID:   req.GetVolumeContentSource().GetVolume().GetVolumeId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq("volume-id")).Return(mockSourceDisk, nil)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					t.Fatalf("expected no error but got %v", err)
				}
			},
		},
		{
			name: "success AZ-ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         map[string]string{},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{ZoneIDTopologyKey: expZoneID},
							},
						},
					},
				}
				expectedSegments := map[string]string{
					WellKnownZoneTopologyKey: expZone,
				}
				if p := plugin.GetPlugin(); p != nil {
					maps.Copy(expectedSegments, p.GetDiskTopologySegments())
				}
				expVol := &csi.Volume{
					CapacityBytes: stdVolSize,
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
					AccessibleTopology: []*csi.Topology{
						{
							Segments: expectedSegments,
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:           req.GetName(),
					AvailabilityZone:   expZone,
					CapacityGiB:        util.BytesToGiB(stdVolSize),
					AvailabilityZoneID: expZoneID,
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					AvailabilityZoneID: expZoneID, CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}

				if expVol.GetAccessibleTopology() != nil {
					if !reflect.DeepEqual(expVol.GetAccessibleTopology(), vol.GetAccessibleTopology()) {
						t.Fatalf("Expected AccessibleTopology to be %+v, got: %+v", expVol.GetAccessibleTopology(), vol.GetAccessibleTopology())
					}
				}
			},
		},
		{
			name: "failure AZ-ID and AZ",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         map[string]string{},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{ZoneIDTopologyKey: expZoneID, WellKnownZoneTopologyKey: expZone},
							},
						},
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:      stdVolSize,
					AvailabilityZone:   expZone,
					AvailabilityZoneID: expZoneID,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(t.Context()), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(nil, cloud.ErrInvalidArgument)

				_, err := awsDriver.CreateVolume(t.Context(), req)
				if err == nil {
					t.Fatal("Expected CreateVolume to fail but got no error")
				}
				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expected InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "restore snapshot",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SnapshotID:       "snapshot-id",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					SnapshotID:    req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				rsp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				snapshotID := ""
				if rsp.GetVolume() != nil && rsp.GetVolume().GetContentSource() != nil && rsp.GetVolume().GetContentSource().GetSnapshot() != nil {
					snapshotID = rsp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId()
				}
				if rsp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId() != "snapshot-id" {
					t.Errorf("Unexpected snapshot ID: %q", snapshotID)
				}
			},
		},
		{
			name: "restore snapshot, volume already exists",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SnapshotID:       req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					SnapshotID:    req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				rsp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				snapshotID := ""
				if rsp.GetVolume() != nil && rsp.GetVolume().GetContentSource() != nil && rsp.GetVolume().GetContentSource().GetSnapshot() != nil {
					snapshotID = rsp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId()
				}
				if rsp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId() != "snapshot-id" {
					t.Errorf("Unexpected snapshot ID: %q", snapshotID)
				}
			},
		},
		{
			name: "restore snapshot, volume already exists with different snapshot ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-id",
							},
						},
					},
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					SnapshotID:    req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(nil, cloud.ErrIdempotentParameterMismatch)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				checkExpectedErrorCode(t, err, codes.AlreadyExists)
			},
		},
		{
			name: "success with valid initialization rate from snapshot",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeInitializationRateKey: "200",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-test",
							},
						},
					},
				}

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SnapshotID:       req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:            stdVolSize,
					SnapshotID:               req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					VolumeInitializationRate: 200,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(t.Context()), gomock.Eq(req.GetName()),
					gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(t.Context(), req); err != nil {
					t.Fatalf("CreateVolume failed: %v", err)
				}
			},
		},
		{
			name: "success with trimOnAttach",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						TrimOnAttachKey: "enabled",
					},
				}

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					TrimOnAttach:  "enabled",
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(t.Context()), gomock.Eq(req.GetName()),
					gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(t.Context(), req); err != nil {
					t.Fatalf("CreateVolume failed: %v", err)
				}
			},
		},
		{
			name: "fail with trimOnAttach when cloning a volume",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						TrimOnAttachKey: "enabled",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "volume-id",
							},
						},
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				awsDriver := ControllerService{
					cloud:    cloud.NewMockCloud(mockCtl),
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				checkExpectedErrorCode(t, err, codes.InvalidArgument)
			},
		},
		{
			name: "fail with invalid initialization rate value",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeInitializationRateKey: "invalid",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-test",
							},
						},
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				if err == nil {
					t.Fatal("Expected CreateVolume to fail but got no error")
				}

				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expected InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "fail no name",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.InvalidArgument {
						t.Fatalf("Expected error code %d, got %d message %s", codes.InvalidArgument, srvErr.Code(), srvErr.Message())
					}
				} else {
					t.Fatalf("Expected error %v, got no error", codes.InvalidArgument)
				}
			},
		},
		{
			name: "success same name and same capacity",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}
				extraReq := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}
				expVol := &csi.Volume{
					CapacityBytes: stdVolSize,
					VolumeId:      "test-vol",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				// Subsequent call returns the created disk
				expectedOpts2 := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts2)).Return(mockDisk, nil)
				resp, err := awsDriver.CreateVolume(ctx, extraReq)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				if vol.GetCapacityBytes() != expVol.GetCapacityBytes() {
					t.Fatalf("Expected volume capacity bytes: %v, got: %v", expVol.GetCapacityBytes(), vol.GetCapacityBytes())
				}

				if vol.GetVolumeId() != expVol.GetVolumeId() {
					t.Fatalf("Expected volume id: %v, got: %v", expVol.GetVolumeId(), vol.GetVolumeId())
				}

				if expVol.GetAccessibleTopology() != nil {
					if !reflect.DeepEqual(expVol.GetAccessibleTopology(), vol.GetAccessibleTopology()) {
						t.Fatalf("Expected AccessibleTopology to be %+v, got: %+v", expVol.GetAccessibleTopology(), vol.GetAccessibleTopology())
					}
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}
			},
		},
		{
			name: "fail same name and different capacity",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}
				extraReq := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      &csi.CapacityRange{RequiredBytes: 10000},
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
				}
				volSizeBytes, err := getVolSizeBytes(req)
				if err != nil {
					t.Fatalf("Unable to get volume size bytes for req: %s", err)
				}
				mockDisk.CapacityGiB = util.BytesToGiB(volSizeBytes)

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: volSizeBytes,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err = awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				// Subsequent failure
				extraExpectedOpts := &cloud.DiskOptions{
					CapacityBytes: util.RoundUpBytes(10000),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   extraReq.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(extraReq.GetName()), gomock.Eq(extraExpectedOpts)).Return(nil, cloud.ErrIdempotentParameterMismatch)
				if _, err := awsDriver.CreateVolume(ctx, extraReq); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.AlreadyExists {
						t.Fatalf("Expected error code %d, got %d", codes.AlreadyExists, srvErr.Code())
					}
				} else {
					t.Fatalf("Expected error %v, got no error", codes.AlreadyExists)
				}
			},
		},
		{
			name: "success no capacity range",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					VolumeCapabilities: stdVolCap,
					Parameters:         stdParams,
				}
				expVol := &csi.Volume{
					CapacityBytes: cloud.DefaultVolumeSize,
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(cloud.DefaultVolumeSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: cloud.DefaultVolumeSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				if vol.GetCapacityBytes() != expVol.GetCapacityBytes() {
					t.Fatalf("Expected volume capacity bytes: %v, got: %v", expVol.GetCapacityBytes(), vol.GetCapacityBytes())
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}
			},
		},
		{
			name: "success with correct round up",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      &csi.CapacityRange{RequiredBytes: 1073741825},
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
				}
				expVol := &csi.Volume{
					CapacityBytes: 2147483648, // 1 GiB + 1 byte = 2 GiB
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(expVol.GetCapacityBytes()),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: expVol.GetCapacityBytes(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				if vol.GetCapacityBytes() != expVol.GetCapacityBytes() {
					t.Fatalf("Expected volume capacity bytes: %v, got: %v", expVol.GetCapacityBytes(), vol.GetCapacityBytes())
				}
			},
		},
		{
			name: "success with volume type gp3",
			testFunc: func(t *testing.T) {
				t.Helper()
				// iops 5000 requires at least 10GB
				volSize := int64(20 * 1024 * 1024 * 1024)
				capRange := &csi.CapacityRange{RequiredBytes: volSize}
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      capRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeGP3,
						IopsKey:       "5000",
						ThroughputKey: "250",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(volSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: volSize,
					VolumeType:    cloud.VolumeTypeGP3,
					IOPS:          5000,
					Throughput:    250,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type gp3a",
			testFunc: func(t *testing.T) {
				t.Helper()
				volSize := util.GiBToBytes(1)
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      &csi.CapacityRange{RequiredBytes: volSize},
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeGP3A,
						IopsKey:       "1000",
						ThroughputKey: "125",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(volSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: volSize,
					VolumeType:    cloud.VolumeTypeGP3A,
					IOPS:          1000,
					Throughput:    125,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type io2a",
			testFunc: func(t *testing.T) {
				t.Helper()
				volSize := util.GiBToBytes(4)
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      &csi.CapacityRange{RequiredBytes: volSize},
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO2A,
						IopsKey:       "100",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(volSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: volSize,
					VolumeType:    cloud.VolumeTypeIO2A,
					IOPS:          100,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type io1 using iopsPerGB",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO1,
						IopsPerGBKey:  "5",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeIO1,
					IOPSPerGB:     5,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
						cloud.IOPSPerGBKey:       "5",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type io1 using iops",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO1,
						IopsKey:       "5",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeIO1,
					IOPS:          5, Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type io2 using iopsPerGB",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO2,
						IopsPerGBKey:  "5",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeIO2,
					IOPSPerGB:     5,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
						cloud.IOPSPerGBKey:       "5",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type io2 using iops",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO2,
						IopsKey:       "5",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeIO2,
					IOPS:          5, Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type sc1",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeSC1,
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeSC1, Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume type standard",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeStandard,
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					VolumeType:    cloud.VolumeTypeStandard, Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume encryption",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						EncryptedKey: "true",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Encrypted:     aws.Bool(true),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with volume encryption with KMS key",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						EncryptedKey: "true",
						KmsKeyIDKey:  "arn:aws:kms:us-east-1:012345678910:key/abcd1234-a123-456a-a12b-a123b4cd56ef",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Encrypted:     aws.Bool(true),
					KmsKeyID:      req.GetParameters()[KmsKeyIDKey],
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with mutable parameters",
			testFunc: func(t *testing.T) {
				t.Helper()
				volSize := int64(20 * 1024 * 1024 * 1024)
				capRange := &csi.CapacityRange{RequiredBytes: volSize}
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      capRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey:   cloud.VolumeTypeGP3,
						IopsKey:         "5000",
						TrimOnAttachKey: "enabled",
					},
					MutableParameters: map[string]string{
						IopsKey:                     "4000",
						ModificationKeyTrimOnAttach: "disabled",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(volSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: volSize,
					VolumeType:    cloud.VolumeTypeGP3,
					IOPS:          4000,
					TrimOnAttach:  "disabled",
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with blockattachuntilinitialized passed to volume context",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						BlockAttachUntilInitializedKey: "true",
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-id",
							},
						},
					},
				}
				expVol := &csi.Volume{
					CapacityBytes: stdVolSize,
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{
						BlockAttachUntilInitializedKey: "true",
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					SnapshotID:    req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				expectedOpts2 := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					SnapshotID:    req.GetVolumeContentSource().GetSnapshot().GetSnapshotId(),
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts2)).Return(mockDisk, nil)
				resp, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}
			},
		},
		{
			name: "fail with invalid volume parameter",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO1,
						IopsPerGBKey:  "5",
						"unknownKey":  "unknownValue",
					},
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err == nil {
					t.Fatalf("Expected CreateVolume to fail but got no error")
				}

				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expect InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "fail with invalid iops parameter",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeGP3,
						IopsKey:       "aaa",
					},
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err == nil {
					t.Fatalf("Expected CreateVolume to fail but got no error")
				}

				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expect InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "fail with invalid throughput parameter",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeGP3,
						ThroughputKey: "aaa",
					},
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err == nil {
					t.Fatalf("Expected CreateVolume to fail but got no error")
				}

				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expect InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "success when volume exists and contains VolumeContext and AccessibleTopology",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         map[string]string{},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{WellKnownZoneTopologyKey: expZone},
							},
						},
					},
				}
				extraReq := &csi.CreateVolumeRequest{
					Name:               "test-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         map[string]string{},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{WellKnownZoneTopologyKey: expZone},
							},
						},
					},
				}
				expectedSegments := map[string]string{
					WellKnownZoneTopologyKey: expZone,
				}
				if p := plugin.GetPlugin(); p != nil {
					maps.Copy(expectedSegments, p.GetDiskTopologySegments())
				}
				expVol := &csi.Volume{
					CapacityBytes: stdVolSize,
					VolumeId:      "vol-test",
					VolumeContext: map[string]string{IsMultiAZKey: "false"},
					AccessibleTopology: []*csi.Topology{
						{
							Segments: expectedSegments,
						},
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				expectedOpts2 := &cloud.DiskOptions{
					CapacityBytes:    stdVolSize,
					AvailabilityZone: expZone, Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts2)).Return(mockDisk, nil)
				resp, err := awsDriver.CreateVolume(ctx, extraReq)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}

				vol := resp.GetVolume()
				if vol == nil {
					t.Fatalf("Expected volume %v, got nil", expVol)
				}

				for expKey, expVal := range expVol.GetVolumeContext() {
					ctx := vol.GetVolumeContext()
					if gotVal, ok := ctx[expKey]; !ok || gotVal != expVal {
						t.Fatalf("Expected volume context for key %v: %v, got: %v", expKey, expVal, gotVal)
					}
				}

				if expVol.GetAccessibleTopology() != nil {
					if !reflect.DeepEqual(expVol.GetAccessibleTopology(), vol.GetAccessibleTopology()) {
						t.Fatalf("Expected AccessibleTopology to be %+v, got: %+v", expVol.GetAccessibleTopology(), vol.GetAccessibleTopology())
					}
				}
			},
		},
		{
			name: "success with extra tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					volumeName          = "random-vol-name"
					extraVolumeTagKey   = "extra-tag-key"
					extraVolumeTagValue = "extra-tag-value"
				)
				req := &csi.CreateVolumeRequest{
					Name:               volumeName,
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				diskOptions := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   volumeName,
						cloud.AwsEbsDriverTagKey: "true",
						extraVolumeTagKey:        extraVolumeTagValue,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(diskOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options: &Options{
						ExtraTags: map[string]string{
							extraVolumeTagKey: extraVolumeTagValue,
						},
					},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with string interpolation in tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					volumeName        = "test-vol-name"
					pvcName           = "test-pvc"
					pvcNamespace      = "test-namespace"
					pvName            = "test-pv"
					tagKey1           = "PVCNameTag"
					tagKey2           = "PVCNamespaceTag"
					tagKey3           = "PVNameTag"
					cliTagKey         = "cliPVNameKey"
					tagTemplateValue1 = "PVCNameTag={{.PVCName}}"
					tagTemplateValue2 = "PVCNamespaceTag={{.PVCNamespace}}"
					tagTemplateValue3 = "PVNameTag={{.PVName}}"
				)

				req := &csi.CreateVolumeRequest{
					Name:               volumeName,
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						"csi.storage.k8s.io/pvc/name":      pvcName,
						"csi.storage.k8s.io/pvc/namespace": pvcNamespace,
						"csi.storage.k8s.io/pv/name":       pvName,
						"tagSpecification_1":               tagTemplateValue1,
						"tagSpecification_2":               tagTemplateValue2,
						"tagSpecification_3":               tagTemplateValue3,
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				diskOptions := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:                    volumeName,
						cloud.AwsEbsDriverTagKey:                  "true",
						"kubernetes.io/created-for/pvc/name":      pvcName,
						"kubernetes.io/created-for/pvc/namespace": pvcNamespace,
						"kubernetes.io/created-for/pv/name":       pvName,
						tagKey1:                                   pvcName,
						tagKey2:                                   pvcNamespace,
						tagKey3:                                   pvName,
						cliTagKey:                                 pvName,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(diskOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{ExtraTags: map[string]string{"cliPVNameKey": "{{.PVName}}"}},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with cluster-id",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					volumeName                        = "random-vol-name"
					clusterID                         = "test-cluster-id"
					expectedOwnerTag                  = "kubernetes.io/cluster/test-cluster-id"
					expectedOwnerTagValue             = "owned"
					expectedNameTag                   = "Name"
					expectedNameTagValue              = "test-cluster-id-dynamic-random-vol-name"
					expectedKubernetesClusterTag      = "KubernetesCluster"
					expectedKubernetesClusterTagValue = "test-cluster-id"
				)
				req := &csi.CreateVolumeRequest{
					Name:               volumeName,
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				diskOptions := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:       volumeName,
						cloud.AwsEbsDriverTagKey:     "true",
						expectedOwnerTag:             expectedOwnerTagValue,
						expectedNameTag:              expectedNameTagValue,
						expectedKubernetesClusterTag: expectedKubernetesClusterTagValue,
						ClusterNameTagKey:            clusterID,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(diskOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options: &Options{
						KubernetesClusterID: clusterID,
					},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "success with legacy tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					volumeName              = "random-vol-name"
					expectedPVCNameTag      = "kubernetes.io/created-for/pvc/name"
					expectedPVCNamespaceTag = "kubernetes.io/created-for/pvc/namespace"
					expectedPVNameTag       = "kubernetes.io/created-for/pv/name"
					pvcNamespace            = "default"
					pvcName                 = "my-pvc"
					pvName                  = volumeName
				)
				req := &csi.CreateVolumeRequest{
					Name:               volumeName,
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						"csi.storage.k8s.io/pvc/name":      pvcName,
						"csi.storage.k8s.io/pvc/namespace": pvcNamespace,
						"csi.storage.k8s.io/pv/name":       pvName,
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				diskOptions := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   volumeName,
						cloud.AwsEbsDriverTagKey: "true",
						expectedPVCNameTag:       pvcName,
						expectedPVCNamespaceTag:  pvcNamespace,
						expectedPVNameTag:        pvName,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(diskOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "fail with invalid volume access modes",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: invalidVolCap,
					Parameters: map[string]string{
						VolumeTypeKey: cloud.VolumeTypeIO1,
						IopsPerGBKey:  "5",
						"unknownKey":  "unknownValue",
					},
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err == nil {
					t.Fatalf("Expected CreateVolume to fail but got no error")
				}

				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expect InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},
		{
			name: "fail with in-flight request",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters:         nil,
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				inFlight := internal.NewInFlight()
				inFlight.Insert(req.GetName())
				defer inFlight.Delete(req.GetName())

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: inFlight,
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)

				checkExpectedErrorCode(t, err, codes.Aborted)
			},
		},
		{
			name: "Fail with IdempotentParameterMismatch error",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "vol-test",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(nil, cloud.ErrIdempotentParameterMismatch)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				checkExpectedErrorCode(t, err, codes.AlreadyExists)
			},
		},
		{
			name: "success multi-attach",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: multiAttachVolCap,
					Parameters:         nil,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes:      stdVolSize,
					MultiAttachEnabled: true,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.CreateVolume(ctx, req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
		{
			name: "fail multi-attach - invalid mount capability",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "random-vol-name",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: invalidMultiAttachVolCap,
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err == nil {
					t.Fatalf("Expected CreateVolume to fail but got no error")
				}
				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if srvErr.Code() != codes.InvalidArgument {
					t.Fatalf("Expect InvalidArgument but got: %s", srvErr.Code())
				}
			},
		},

		{
			name: "success user tags override cluster tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					volumeName  = "test-vol"
					clusterID   = "test-cluster"
					userNameTag = "user-specified-name"
				)
				req := &csi.CreateVolumeRequest{
					Name:               volumeName,
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						"tagSpecification_1": "Name=" + userNameTag,
					},
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         req.GetName(),
					AvailabilityZone: expZone,
					CapacityGiB:      util.BytesToGiB(stdVolSize),
				}

				// Expected tags: user tag should override cluster tag
				expectedTags := map[string]string{
					cloud.VolumeNameTagKey:                 volumeName,
					cloud.AwsEbsDriverTagKey:               "true",
					ResourceLifecycleTagPrefix + clusterID: ResourceLifecycleOwned,
					NameTag:                                userNameTag, // User tag overrides cluster tag
					KubernetesClusterTag:                   clusterID,
					ClusterNameTagKey:                      clusterID,
				}

				diskOptions := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags:          expectedTags,
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(diskOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options: &Options{
						KubernetesClusterID: clusterID,
					},
				}

				_, err := awsDriver.CreateVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestCreateVolumeTopologySelection(t *testing.T) {
	volumeSize := int64(5 * 1024 * 1024 * 1024)
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}
	outpostArn, err := arn.Parse(strings.ReplaceAll(testOutpostARN, "outpost/", ""))
	require.NoError(t, err)

	regionalTopology := func(zone string) *csi.Topology {
		return &csi.Topology{
			Segments: map[string]string{
				ZoneTopologyKey:          zone,
				WellKnownZoneTopologyKey: zone,
				OSTopologyKey:            "linux",
			},
		}
	}
	outpostTopology := func(zone string) *csi.Topology {
		segments := map[string]string{
			OSTopologyKey:   "linux",
			AwsAccountIDKey: outpostArn.AccountID,
			AwsOutpostIDKey: outpostArn.Resource,
			AwsRegionKey:    outpostArn.Region,
			AwsPartitionKey: outpostArn.Partition,
		}
		if zone != "" {
			segments[ZoneTopologyKey] = zone
			segments[WellKnownZoneTopologyKey] = zone
		}
		return &csi.Topology{Segments: segments}
	}

	testCases := []struct {
		name               string
		requirement        *csi.TopologyRequirement
		expectedZone       string
		expectedZoneID     string
		expectedOutpostArn string
		expectedCode       codes.Code
	}{
		{
			name: "regional preferred topology does not use Outpost requisite fields",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{outpostTopology("us-west-2a"), regionalTopology(expZone)},
				Preferred: []*csi.Topology{regionalTopology(expZone)},
			},
			expectedZone: expZone,
		},
		{
			name: "Outpost preferred topology does not use regional requisite fields",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: expZone,
							ZoneIDTopologyKey:        expZoneID,
						},
					},
					outpostTopology("us-west-2a"),
				},
				Preferred: []*csi.Topology{outpostTopology("us-west-2a")},
			},
			expectedZone:       "us-west-2a",
			expectedOutpostArn: testOutpostARN,
		},
		{
			name: "partial Outpost preferred topology does not hide a later regional topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					regionalTopology(expZone),
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					regionalTopology(expZone),
				},
			},
			expectedZone: expZone,
		},
		{
			name: "partial Outpost requisite topology does not hide a later regional topology",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					regionalTopology(expZone),
				},
			},
			expectedZone: expZone,
		},
		{
			name: "skip zoneless Outpost rather than complete it from a later entry",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					outpostTopology(""),
					regionalTopology(expZone),
					outpostTopology("us-west-2a"),
				},
				Requisite: []*csi.Topology{
					outpostTopology(""),
					regionalTopology(expZone),
					outpostTopology("us-west-2a"),
				},
			},
			expectedZone: expZone,
		},
		{
			name: "skip zoneless Outpost requisite before a usable Outpost",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{outpostTopology(""), outpostTopology("us-west-2a")},
			},
			expectedZone:       "us-west-2a",
			expectedOutpostArn: testOutpostARN,
		},
		{
			name: "fail zoneless Outpost requisite without creating a volume",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{outpostTopology("")},
				Requisite: []*csi.Topology{outpostTopology("")},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "fail partial Outpost requisite without creating a volume",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
				},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "OS-only requisite has no usable placement",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{OSTopologyKey: "linux"}},
				},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "skip unknown-only preferred entry for complete Outpost placement",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{"example.com/rack": "rack-1"}},
					outpostTopology("us-west-2a"),
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{"example.com/rack": "rack-1"}},
					outpostTopology("us-west-2a"),
				},
			},
			expectedZone:       "us-west-2a",
			expectedOutpostArn: testOutpostARN,
		},
		{
			name: "unknown keys do not hide incomplete Outpost placement",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						AwsOutpostIDKey:    outpostArn.Resource,
						"example.com/rack": "rack-1",
					}},
				},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "unusable preferred without requisite allows unrestricted placement",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{outpostTopology("")},
			},
		},
		{
			name: "zone ID preferred does not use a later zone name",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
					regionalTopology(expZone),
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
					regionalTopology(expZone),
				},
			},
			expectedZoneID: expZoneID,
		},
		{
			name: "mixed immediate binding keeps coarse preferred topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					regionalTopology("us-west-2a"),
					regionalTopology(expZone),
					outpostTopology("us-west-2a"),
				},
				Requisite: []*csi.Topology{
					regionalTopology("us-west-2a"),
					regionalTopology(expZone),
					outpostTopology("us-west-2a"),
				},
			},
			expectedZone: "us-west-2a",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.CreateVolumeRequest{
				Name:                      "test-volume",
				CapacityRange:             &csi.CapacityRange{RequiredBytes: volumeSize},
				VolumeCapabilities:        volumeCapabilities,
				AccessibilityRequirements: tc.requirement,
			}
			expectedOpts := &cloud.DiskOptions{
				CapacityBytes:      volumeSize,
				AvailabilityZone:   tc.expectedZone,
				AvailabilityZoneID: tc.expectedZoneID,
				OutpostArn:         tc.expectedOutpostArn,
				Tags: map[string]string{
					cloud.VolumeNameTagKey:   req.GetName(),
					cloud.AwsEbsDriverTagKey: "true",
				},
			}
			resolvedZone := tc.expectedZone
			if resolvedZone == "" {
				resolvedZone = expZone
			}
			mockDisk := &cloud.Disk{
				VolumeID:           "vol-test",
				AvailabilityZone:   resolvedZone,
				AvailabilityZoneID: tc.expectedZoneID,
				CapacityGiB:        util.BytesToGiB(volumeSize),
				OutpostArn:         tc.expectedOutpostArn,
			}

			mockCtl := gomock.NewController(t)
			mockCloud := cloud.NewMockCloud(mockCtl)
			if tc.expectedCode == codes.OK {
				mockCloud.EXPECT().CreateDisk(testutil.AnyContext(), req.GetName(), expectedOpts).Return(mockDisk, nil)
			}

			driver := ControllerService{
				cloud:    mockCloud,
				inFlight: internal.NewInFlight(),
				options:  &Options{},
			}

			response, err := driver.CreateVolume(t.Context(), req)
			require.Equal(t, tc.expectedCode, status.Code(err))
			if tc.expectedCode != codes.OK {
				require.Nil(t, response)
				return
			}
			require.NoError(t, err)
			require.Len(t, response.GetVolume().GetAccessibleTopology(), 1)
			segments := response.GetVolume().GetAccessibleTopology()[0].GetSegments()
			assert.Equal(t, resolvedZone, segments[WellKnownZoneTopologyKey])
			if tc.expectedOutpostArn != "" {
				assert.Equal(t, outpostArn.Resource, segments[AwsOutpostIDKey])
				assert.Equal(t, outpostArn.Partition, segments[AwsPartitionKey])
				assert.Equal(t, outpostArn.Region, segments[AwsRegionKey])
				assert.Equal(t, outpostArn.AccountID, segments[AwsAccountIDKey])
			} else {
				assert.NotContains(t, segments, AwsOutpostIDKey)
			}
		})
	}
}

func TestCreateVolumeWithFormattingParameters(t *testing.T) {
	stdVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}
	stdVolSize := int64(5 * 1024 * 1024 * 1024)
	stdCapRange := &csi.CapacityRange{RequiredBytes: stdVolSize}

	testCases := []struct {
		name                       string
		formattingOptionParameters map[string]string
		errExpected                bool
	}{
		{
			name: "success with block size",
			formattingOptionParameters: map[string]string{
				BlockSizeKey: "4096",
			},
			errExpected: false,
		},
		{
			name: "success with inode size",
			formattingOptionParameters: map[string]string{
				InodeSizeKey: "256",
			},
			errExpected: false,
		},
		{
			name: "success with bytes-per-inode",
			formattingOptionParameters: map[string]string{
				BytesPerInodeKey: "8192",
			},
			errExpected: false,
		},
		{
			name: "success with number-of-inodes",
			formattingOptionParameters: map[string]string{
				NumberOfInodesKey: "13107200",
			},
			errExpected: false,
		},
		{
			name: "success with ext4 big alloc option",
			formattingOptionParameters: map[string]string{
				Ext4BigAllocKey: "true",
			},
			errExpected: false,
		},
		{
			name: "success with ext4 bigalloc option and custom cluster size",
			formattingOptionParameters: map[string]string{
				Ext4BigAllocKey:    "true",
				Ext4ClusterSizeKey: "16384",
			},
			errExpected: false,
		},
		{
			name: "success with ext4 encryption support",
			formattingOptionParameters: map[string]string{
				Ext4EncryptionSupportKey: "true",
			},
			errExpected: false,
		},
		{
			name: "failure with IOPSPerGBKey",
			formattingOptionParameters: map[string]string{
				IopsPerGBKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with block size",
			formattingOptionParameters: map[string]string{
				BlockSizeKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with inode size",
			formattingOptionParameters: map[string]string{
				InodeSizeKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with bytes-per-inode",
			formattingOptionParameters: map[string]string{
				BytesPerInodeKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with number-of-inodes",
			formattingOptionParameters: map[string]string{
				NumberOfInodesKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with ext4 custom cluster size",
			formattingOptionParameters: map[string]string{
				Ext4BigAllocKey:    "true",
				Ext4ClusterSizeKey: "wrong_value",
			},
			errExpected: true,
		},
		{
			name: "failure with ext4 bigalloc option and cluster size mismatch",
			formattingOptionParameters: map[string]string{
				Ext4BigAllocKey:    "false",
				Ext4ClusterSizeKey: "16384",
			},
			errExpected: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)

			req := &csi.CreateVolumeRequest{
				Name:               "random-vol-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCap,
				Parameters:         tc.formattingOptionParameters,
			}

			ctx := t.Context()

			mockDisk := &cloud.Disk{
				VolumeID:         req.GetName(),
				AvailabilityZone: expZone,
				CapacityGiB:      util.BytesToGiB(stdVolSize),
			}

			mockCtl := gomock.NewController(t)

			mockCloud := cloud.NewMockCloud(mockCtl)

			// CreateDisk not called on Unhappy Case
			if !tc.errExpected {
				expectedOpts := &cloud.DiskOptions{
					CapacityBytes: stdVolSize,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOpts)).Return(mockDisk, nil)
				defer mockCtl.Finish()
			}

			awsDriver := ControllerService{
				cloud:    mockCloud,
				inFlight: internal.NewInFlight(),
				options:  &Options{},
			}

			response, err := awsDriver.CreateVolume(ctx, req)

			// Splits happy case tests from unhappy case tests
			if !tc.errExpected {
				require.NoErrorf(t, err, "Unexpected error: %v", err)

				volCtx := response.GetVolume().GetVolumeContext()

				for formattingParamKey, formattingParamValue := range tc.formattingOptionParameters {
					createdFormattingParamValue, ok := volCtx[formattingParamKey]
					assert.Truef(ok, "Missing key %s in VolumeContext", formattingParamKey)

					assert.Equalf(createdFormattingParamValue, formattingParamValue, "Invalid %s in VolumeContext", formattingParamKey)
				}
			} else {
				require.Error(t, err, "CreateVolume did not return an error")

				checkExpectedErrorCode(t, err, codes.InvalidArgument)
			}
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.DeleteVolumeRequest{
					VolumeId: "vol-test",
				}
				expResp := &csi.DeleteVolumeResponse{}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().DeleteDisk(gomock.Eq(ctx), gomock.Eq(req.GetVolumeId())).Return(true, nil)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.DeleteVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
				if !reflect.DeepEqual(resp, expResp) {
					t.Fatalf("Expected resp to be %+v, got: %+v", expResp, resp)
				}
			},
		},
		{
			name: "success invalid volume id",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.DeleteVolumeRequest{
					VolumeId: "invalid-volume-name",
				}
				expResp := &csi.DeleteVolumeResponse{}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().DeleteDisk(gomock.Eq(ctx), gomock.Eq(req.GetVolumeId())).Return(false, cloud.ErrNotFound)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.DeleteVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					t.Fatalf("Unexpected error: %v", srvErr.Code())
				}
				if !reflect.DeepEqual(resp, expResp) {
					t.Fatalf("Expected resp to be %+v, got: %+v", expResp, resp)
				}
			},
		},
		{
			name: "fail delete disk",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.DeleteVolumeRequest{
					VolumeId: "test-vol",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().DeleteDisk(gomock.Eq(ctx), gomock.Eq(req.GetVolumeId())).Return(false, errors.New("DeleteDisk could not delete volume"))
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.DeleteVolume(ctx, req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.Internal {
						t.Fatalf("Unexpected error: %v", srvErr.Code())
					}
				} else {
					t.Fatalf("Expected error, got nil")
				}

				if resp != nil {
					t.Fatalf("Expected resp to be nil, got: %+v", resp)
				}
			},
		},
		{
			name: "fail another request already in-flight",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.DeleteVolumeRequest{
					VolumeId: "vol-test",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				inFlight := internal.NewInFlight()
				inFlight.Insert(req.GetVolumeId())
				defer inFlight.Delete(req.GetVolumeId())
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: inFlight,
					options:  &Options{},
				}
				_, err := awsDriver.DeleteVolume(ctx, req)

				checkExpectedErrorCode(t, err, codes.Aborted)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestPickVolumeTopologyForClone(t *testing.T) {
	testCases := []struct {
		name                   string
		requirement            *csi.TopologyRequirement
		sourceVolumeZone       string
		sourceVolumeOutpostArn string
		sourceVolumeZoneID     string
		expErr                 bool
		expectedCode           codes.Code
		expectedTopology       *volumeTopology
	}{
		{
			name:               "nil requirement keeps source placement",
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
		},
		{
			name: "matching zone and zone ID",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{{Segments: map[string]string{
					WellKnownZoneTopologyKey: expZone,
					ZoneIDTopologyKey:        expZoneID,
				}}},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
		},
		{
			name: "matching zone does not hide conflicting zone ID",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{{Segments: map[string]string{
					WellKnownZoneTopologyKey: expZone,
					ZoneIDTopologyKey:        "usw2-az1",
				}}},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
			expErr:             true,
		},
		{
			name: "matching zone ID does not hide conflicting zone",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{{Segments: map[string]string{
					WellKnownZoneTopologyKey: "us-east-1a",
					ZoneIDTopologyKey:        expZoneID,
				}}},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
			expErr:             true,
		},
		{
			name: "skip conflicting preferred entry for later matching entry",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone, ZoneIDTopologyKey: "usw2-az1"}},
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone, ZoneIDTopologyKey: "usw2-az1"}},
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
				},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
			expectedTopology:   &volumeTopology{zoneID: expZoneID},
		},
		{
			name: "fall back from preferred to matching requisite entry",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
				},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
			expectedTopology:   &volumeTopology{zoneID: expZoneID},
		},
		{
			name: "reject incomplete requisite for clone",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{{Segments: map[string]string{AwsOutpostIDKey: "op-test"}}},
			},
			sourceVolumeZone:   expZone,
			sourceVolumeZoneID: expZoneID,
			expectedCode:       codes.ResourceExhausted,
		},
		{
			name:                   "no requirement",
			requirement:            &csi.TopologyRequirement{},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 false,
		},
		{
			name: "matching AZ and outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          expZone,
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "aws",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 false,
		},
		{
			name: "matching AZ matching outpostARN only on WellKnownZoneTopologyKey",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          "us-east-1b",
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "aws",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 false,
		},
		{
			name: "matching AZ matching outpostARN only on ZoneTopologyKey",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          expZone,
							WellKnownZoneTopologyKey: "us-east-1a",
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "aws",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "matching AZ wrong outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          expZone,
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "diff",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "wrong AZ matching outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          "us-east-1b",
							WellKnownZoneTopologyKey: "us-east-1a",
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "aws",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "wrong AZ wrong outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          "us-east-1b",
							WellKnownZoneTopologyKey: "us-east-1a",
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "diff",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "matching AZ wrong outpostARN but only preferred",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          expZone,
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "diff",
						},
					},
				},
			},
			sourceVolumeZone:       expZone,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 false,
		},
		{
			name: "matching AZ-ID and outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneIDTopologyKey: expZoneID,
							AwsAccountIDKey:   "222222222222",
							AwsOutpostIDKey:   "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:      "us-west-2",
							AwsPartitionKey:   "aws",
						},
					},
				},
			},
			sourceVolumeZoneID:     expZoneID,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 false,
		},
		{
			name: "matching AZ-ID wrong outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneIDTopologyKey: expZoneID,
							AwsAccountIDKey:   "222222222222",
							AwsOutpostIDKey:   "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:      "us-west-2",
							AwsPartitionKey:   "diff",
						},
					},
				},
			},
			sourceVolumeZoneID:     expZoneID,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "wrong AZ-ID matching outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneIDTopologyKey: "usw2-az1",
							AwsAccountIDKey:   "222222222222",
							AwsOutpostIDKey:   "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:      "us-west-2",
							AwsPartitionKey:   "aws",
						},
					},
				},
			},
			sourceVolumeZone:       expZoneID,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
		{
			name: "wrong AZ-ID wrong outpostARN",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneIDTopologyKey:        "usw2-az1",
							WellKnownZoneTopologyKey: "us-east-1a",
							AwsAccountIDKey:          "222222222222",
							AwsOutpostIDKey:          "aa-aaaaaaaaaaaaaaaaa",
							AwsRegionKey:             "us-west-2",
							AwsPartitionKey:          "diff",
						},
					},
				},
			},
			sourceVolumeZoneID:     expZoneID,
			sourceVolumeOutpostArn: "arn:aws:outposts:us-west-2:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
			expErr:                 true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sourceTopology := volumeTopology{
				zone:       tc.sourceVolumeZone,
				zoneID:     tc.sourceVolumeZoneID,
				outpostArn: tc.sourceVolumeOutpostArn,
			}
			expectedCode := tc.expectedCode
			if tc.expErr {
				expectedCode = codes.ResourceExhausted
			}
			actual, err := pickVolumeTopology(tc.requirement, &sourceTopology)
			require.Equal(t, expectedCode, status.Code(err))
			if expectedCode == codes.OK {
				expected := sourceTopology
				if tc.expectedTopology != nil {
					expected = *tc.expectedTopology
				}
				assert.Equal(t, expected, actual)
			} else {
				assert.Equal(t, volumeTopology{}, actual)
			}
		})
	}
}

func TestPickVolumeTopology(t *testing.T) {
	rawOutpostArn := testOutpostARN
	outpostArn, _ := arn.Parse(strings.ReplaceAll(rawOutpostArn, "outpost/", ""))
	zonelessOutpost := &csi.Topology{
		Segments: map[string]string{
			AwsAccountIDKey: outpostArn.AccountID,
			AwsOutpostIDKey: outpostArn.Resource,
			AwsRegionKey:    outpostArn.Region,
			AwsPartitionKey: outpostArn.Partition,
		},
	}

	testCases := []struct {
		name         string
		requirement  *csi.TopologyRequirement
		expected     volumeTopology
		expectedCode codes.Code
	}{
		{
			name: "prefer well-known zone key",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{ZoneTopologyKey: ""},
					},
					{
						Segments: map[string]string{ZoneTopologyKey: expZone, WellKnownZoneTopologyKey: "foobar"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{ZoneTopologyKey: expZone, WellKnownZoneTopologyKey: "foobar"},
					},
				},
			},
			expected: volumeTopology{zone: "foobar"},
		},
		{
			name: "use deprecated zone key",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{ZoneTopologyKey: expZone},
					},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "fall back to requisite",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{WellKnownZoneTopologyKey: expZone},
					},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip OS-only preferred topology for a usable requisite zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{"kubernetes.io/os": "linux"},
					},
				},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{"kubernetes.io/os": "linux"},
					},
					{
						Segments: map[string]string{WellKnownZoneTopologyKey: expZone},
					},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "unknown-only requisite has no usable placement",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						OSTopologyKey:      "linux",
						"example.com/rack": "rack-1",
					}},
				},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "unknown keys do not affect preferred zone placement",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: expZone,
						"example.com/rack":       "rack-1",
					}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "unknown keys do not affect requisite zone ID placement",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						ZoneIDTopologyKey:  expZoneID,
						"example.com/rack": "rack-1",
					}},
				},
			},
			expected: volumeTopology{zoneID: expZoneID},
		},
		{
			name: "incomplete preferred Outpost and unknown-only requisite have no usable placement",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{zonelessOutpost},
				Requisite: []*csi.Topology{
					zonelessOutpost,
					{Segments: map[string]string{"example.com/rack": "rack-1"}},
				},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "skip partial Outpost before preferred zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip partial Outpost before requisite zone",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip partial Outpost preferred topology for requisite zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{AwsOutpostIDKey: outpostArn.Resource}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip empty zone before preferred zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: ""}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip complete zoneless Outpost before preferred zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					zonelessOutpost,
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip complete zoneless Outpost before requisite zone",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					zonelessOutpost,
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "skip complete zoneless Outpost preferred for requisite zone",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{zonelessOutpost},
				Requisite: []*csi.Topology{
					zonelessOutpost,
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "fail complete zoneless Outpost requisite",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{zonelessOutpost},
				Requisite: []*csi.Topology{zonelessOutpost},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name: "unusable preferred without requisite allows unrestricted placement",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{zonelessOutpost},
			},
		},
		{
			name: "select zone ID",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{ZoneIDTopologyKey: expZoneID},
					},
				},
			},
			expected: volumeTopology{zoneID: expZoneID},
		},
		{
			name: "keep preferred zone ID without a later zone name",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zoneID: expZoneID},
		},
		{
			name: "keep requisite zone ID without a later zone name",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zoneID: expZoneID},
		},
		{
			name: "keep preferred zone ID without a requisite zone name",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: expZoneID}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: expZone}},
				},
			},
			expected: volumeTopology{zoneID: expZoneID},
		},
		{
			name: "select Outpost",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          outpostArn.AccountID,
							AwsOutpostIDKey:          outpostArn.Resource,
							AwsRegionKey:             outpostArn.Region,
							AwsPartitionKey:          outpostArn.Partition,
						},
					},
				},
			},
			expected: volumeTopology{
				zone:       expZone,
				outpostArn: rawOutpostArn,
			},
		},
		{
			name: "select Outpost from requisite",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          outpostArn.AccountID,
							AwsOutpostIDKey:          outpostArn.Resource,
							AwsRegionKey:             outpostArn.Region,
							AwsPartitionKey:          outpostArn.Partition,
						},
					},
				},
			},
			expected: volumeTopology{
				zone:       expZone,
				outpostArn: rawOutpostArn,
			},
		},
		{
			name: "select only fields from preferred regional topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: expZone,
						},
					},
				},
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{WellKnownZoneTopologyKey: expZone},
					},
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: "us-west-2a",
							ZoneIDTopologyKey:        "usw2-az1",
							AwsAccountIDKey:          outpostArn.AccountID,
							AwsOutpostIDKey:          outpostArn.Resource,
							AwsRegionKey:             outpostArn.Region,
							AwsPartitionKey:          outpostArn.Partition,
						},
					},
				},
			},
			expected: volumeTopology{zone: expZone},
		},
		{
			name: "select only fields from first Outpost topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: expZone,
							AwsAccountIDKey:          outpostArn.AccountID,
							AwsOutpostIDKey:          outpostArn.Resource,
							AwsRegionKey:             outpostArn.Region,
							AwsPartitionKey:          outpostArn.Partition,
						},
					},
					{
						Segments: map[string]string{
							WellKnownZoneTopologyKey: "us-west-2a",
							ZoneIDTopologyKey:        "usw2-az1",
						},
					},
				},
			},
			expected: volumeTopology{
				zone:       expZone,
				outpostArn: rawOutpostArn,
			},
		},
		{
			name: "keep coarse preferred topology before full Outpost topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{
							ZoneTopologyKey:          "us-west-2a",
							WellKnownZoneTopologyKey: "us-west-2a",
							OSTopologyKey:            "linux",
						},
					},
					{
						Segments: map[string]string{
							ZoneTopologyKey:          expZone,
							WellKnownZoneTopologyKey: expZone,
							OSTopologyKey:            "linux",
						},
					},
					{
						Segments: map[string]string{
							ZoneTopologyKey:          "us-west-2a",
							WellKnownZoneTopologyKey: "us-west-2a",
							OSTopologyKey:            "linux",
							AwsAccountIDKey:          outpostArn.AccountID,
							AwsOutpostIDKey:          outpostArn.Resource,
							AwsRegionKey:             outpostArn.Region,
							AwsPartitionKey:          outpostArn.Partition,
						},
					},
				},
			},
			expected: volumeTopology{zone: "us-west-2a"},
		},
		{
			name: "empty topology",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{{}},
				Requisite: []*csi.Topology{{}},
			},
			expectedCode: codes.ResourceExhausted,
		},
		{
			name:        "empty requirement",
			requirement: &csi.TopologyRequirement{},
		},
		{
			name: "nil requirement",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual, err := pickVolumeTopology(tc.requirement, nil)
			assert.Equal(t, tc.expectedCode, status.Code(err))
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestPickVolumeTopologyIncompletePlacement(t *testing.T) {
	for _, key := range []string{
		WellKnownZoneTopologyKey, ZoneTopologyKey, ZoneIDTopologyKey,
		AwsPartitionKey, AwsRegionKey, AwsAccountIDKey, AwsOutpostIDKey,
	} {
		t.Run(key, func(t *testing.T) {
			value := "present"
			if key == WellKnownZoneTopologyKey || key == ZoneTopologyKey || key == ZoneIDTopologyKey {
				value = ""
			}
			requirement := &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{key: value, "example.com/rack": "rack-1"}},
				},
			}
			actual, err := pickVolumeTopology(requirement, nil)
			assert.Equal(t, codes.ResourceExhausted, status.Code(err))
			assert.Equal(t, volumeTopology{}, actual)
		})
	}
}

func TestBuildOutpostArn(t *testing.T) {
	expRawOutpostArn := testOutpostARN
	testCases := []struct {
		name         string
		awsPartition string
		awsRegion    string
		awsAccountID string
		awsOutpostID string
		expectedArn  string
	}{
		{
			name:         "all fields are present",
			awsPartition: "aws",
			awsRegion:    "us-west-2",
			awsOutpostID: "op-0aaa000a0aaaa00a0",
			awsAccountID: "111111111111",
			expectedArn:  expRawOutpostArn,
		},
		{
			name:         "partition is missing",
			awsRegion:    "us-west-2",
			awsOutpostID: "op-0aaa000a0aaaa00a0",
			awsAccountID: "111111111111",
			expectedArn:  "",
		},
		{
			name:         "region is missing",
			awsPartition: "aws",
			awsOutpostID: "op-0aaa000a0aaaa00a0",
			awsAccountID: "111111111111",
			expectedArn:  "",
		},
		{
			name:         "account id is missing",
			awsPartition: "aws",
			awsRegion:    "us-west-2",
			awsOutpostID: "op-0aaa000a0aaaa00a0",
			expectedArn:  "",
		},
		{
			name:         "outpost id is missing",
			awsPartition: "aws",
			awsRegion:    "us-west-2",
			awsAccountID: "111111111111",
			expectedArn:  "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			segment := map[string]string{
				AwsRegionKey:    tc.awsRegion,
				AwsPartitionKey: tc.awsPartition,
				AwsAccountIDKey: tc.awsAccountID,
				AwsOutpostIDKey: tc.awsOutpostID,
			}
			actual := BuildOutpostArn(segment)
			if actual != tc.expectedArn {
				t.Fatalf("Expected %v, got outpostArn: %v", tc.expectedArn, actual)
			}
		})
	}
}

func TestCreateSnapshot(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success outpost",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name: "test-snapshot",
					Parameters: map[string]string{
						"outpostArn": "arn:aws:outposts:us-east-1:222222222222:outpost/aa-aaaaaaaaaaaaaaaaa",
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
					OutpostArn: req.GetParameters()["outpostArn"]}
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with cluster-id",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName          = "test-snapshot"
					clusterID             = "test-cluster-id"
					expectedOwnerTag      = "kubernetes.io/cluster/test-cluster-id"
					expectedOwnerTagValue = "owned"
					expectedNameTag       = "Name"
					expectedNameTagValue  = "test-cluster-id-dynamic-test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name:           snapshotName,
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: "true",
						expectedOwnerTag:         expectedOwnerTagValue,
						expectedNameTag:          expectedNameTagValue,
						ClusterNameTagKey:        clusterID,
					},
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options: &Options{
						KubernetesClusterID: clusterID,
					},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with extra tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName        = "test-snapshot"
					extraVolumeTagKey   = "extra-tag-key"
					extraVolumeTagValue = "extra-tag-value"
				)
				req := &csi.CreateSnapshotRequest{
					Name:           snapshotName,
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: "true",
						extraVolumeTagKey:        extraVolumeTagValue,
					},
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options: &Options{
						ExtraTags: map[string]string{
							extraVolumeTagKey: extraVolumeTagValue,
						},
					},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "fail no name",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				if _, err := awsDriver.CreateSnapshot(t.Context(), req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.InvalidArgument {
						t.Fatalf("Expected error code %d, got %d message %s", codes.InvalidArgument, srvErr.Code(), srvErr.Message())
					}
				} else {
					t.Fatalf("Expected error %v, got no error", codes.InvalidArgument)
				}
			},
		},
		{
			name: "fail outpost arn not valid",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name: "test-snapshot",
					Parameters: map[string]string{
						"outpostArn": "notAnArn",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				checkExpectedErrorCode(t, err, codes.InvalidArgument)
			},
		},
		{
			name: "fail same name different volume ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				extraReq := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-xxx",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.OK {
						t.Fatalf("Expected error code %d, got %d message %s", codes.OK, srvErr.Code(), srvErr.Message())
					}
					t.Fatalf("Unexpected error: %v", err)
				}
				snap := resp.GetSnapshot()
				if snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}

				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(extraReq.GetName())).Return(mockSnapshot, nil)
				_, err = awsDriver.CreateSnapshot(ctx, extraReq)
				if err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.AlreadyExists {
						t.Fatalf("Expected error code %d, got %d message %s", codes.AlreadyExists, srvErr.Code(), srvErr.Message())
					}
				} else {
					t.Fatalf("Expected error %v, got no error", codes.AlreadyExists)
				}
			},
		},
		{
			name: "success same name same volume ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				extraReq := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				snap := resp.GetSnapshot()
				if snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}

				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(extraReq.GetName())).Return(mockSnapshot, nil)
				_, err = awsDriver.CreateSnapshot(ctx, extraReq)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			},
		},
		{
			name: "fail with another request in-flight",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				inFlight := internal.NewInFlight()
				inFlight.Insert(req.GetName())
				defer inFlight.Delete(req.GetName())

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: inFlight,
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(t.Context(), req)

				checkExpectedErrorCode(t, err, codes.Aborted)
			},
		},
		{
			name: "success with VolumeSnapshotClass tags",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName  = "test-snapshot"
					extraTagKey   = "test-key"
					extraTagValue = "test-value"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"tagSpecification_1": fmt.Sprintf("%s=%s", extraTagKey, extraTagValue),
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
						extraTagKey:              extraTagValue,
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with VolumeSnapshotClass with Name tag and cluster id",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
					nameTagValue = "test-name-tag-value"
					clusterID    = "test-cluster-id"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"tagSpecification_1": NameTag + "=" + nameTagValue,
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey:               snapshotName,
						cloud.AwsEbsDriverTagKey:               isManagedByDriver,
						NameTag:                                nameTagValue,
						ResourceLifecycleTagPrefix + clusterID: ResourceLifecycleOwned,
						ClusterNameTagKey:                      clusterID,
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{KubernetesClusterID: clusterID},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with EnableFastSnapshotRestore - normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"fastSnapshotRestoreAvailabilityZones": "us-east-1a, us-east-1f",
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
					},
				}

				expOutput := &ec2.EnableFastSnapshotRestoresOutput{
					Successful: []types.EnableFastSnapshotRestoreSuccessItem{{
						AvailabilityZone: aws.String("us-east-1a,us-east-1f"),
						SnapshotId:       aws.String("snap-test-id")}},
					Unsuccessful: []types.EnableFastSnapshotRestoreErrorItem{},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().AvailabilityZones(gomock.Eq(ctx)).Return(map[string]struct{}{
					"us-east-1a": {}, "us-east-1f": {}}, nil).MinTimes(1)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil).MinTimes(1)
				mockCloud.EXPECT().EnableFastSnapshotRestores(gomock.Eq(ctx), gomock.Eq([]string{"us-east-1a", "us-east-1f"}), gomock.Eq(mockSnapshot.SnapshotID)).Return(expOutput, nil).MinTimes(1)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with snapshot lock governance mode",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						LockMode:     "governance",
						LockDuration: "1",
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				expSnapshotLockOptions := &cloud.SnapshotLockOptions{
					SnapshotId:   &mockSnapshot.SnapshotID,
					LockMode:     types.LockModeGovernance,
					LockDuration: aws.Int32(1),
				}

				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().LockSnapshot(gomock.Eq(ctx), gomock.Eq(expSnapshotLockOptions)).Return(nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with snapshot lock compliance mode",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						LockMode:          "compliance",
						LockDuration:      "7",
						LockCoolOffPeriod: "24",
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				expSnapshotLockOptions := &cloud.SnapshotLockOptions{
					SnapshotId:    &mockSnapshot.SnapshotID,
					LockMode:      types.LockModeCompliance,
					LockDuration:  aws.Int32(7),
					CoolOffPeriod: aws.Int32(24),
				}

				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().LockSnapshot(gomock.Eq(ctx), gomock.Eq(expSnapshotLockOptions)).Return(nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "success with snapshot lock governance mode with expiration date",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				expirationDate := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
				expectedTime, _ := time.Parse(time.RFC3339, expirationDate)
				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						LockMode:           "governance",
						LockExpirationDate: expirationDate,
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				expSnapshotLockOptions := &cloud.SnapshotLockOptions{
					SnapshotId:     &mockSnapshot.SnapshotID,
					LockMode:       types.LockModeGovernance,
					ExpirationDate: &expectedTime,
				}

				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().LockSnapshot(gomock.Eq(ctx), gomock.Eq(expSnapshotLockOptions)).Return(nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "fail with snapshot lock and cleanup snapshot",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						LockMode:     "governance",
						LockDuration: "1",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}

				expSnapshotLockOptions := &cloud.SnapshotLockOptions{
					SnapshotId:   &mockSnapshot.SnapshotID,
					LockMode:     types.LockModeGovernance,
					LockDuration: aws.Int32(1),
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().LockSnapshot(gomock.Eq(ctx), gomock.Eq(expSnapshotLockOptions)).Return(errors.New("Failed to lock snapshot"))
				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq(mockSnapshot.SnapshotID)).Return(true, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err == nil {
					t.Fatalf("Expected error, got nil")
				}
			},
		},
		{
			name: "should still call LockSnapshot without all required parameters",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						LockCoolOffPeriod: "2",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				expSnapshotLockOptions := &cloud.SnapshotLockOptions{
					SnapshotId:    &mockSnapshot.SnapshotID,
					CoolOffPeriod: aws.Int32(2),
				}

				expectedSnapshotOpts := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(expectedSnapshotOpts)).Return(mockSnapshot, nil)
				mockCloud.EXPECT().LockSnapshot(gomock.Eq(ctx), gomock.Eq(expSnapshotLockOptions)).Return(errors.New("Failed to lock snapshot due to missing parameters"))
				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq(mockSnapshot.SnapshotID)).Return(true, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err == nil {
					t.Fatalf("Expected error, got nil")
				}
			},
		},
		{
			name: "success with EnableFastSnapshotRestore - failed to get availability zones",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"fastSnapshotRestoreAvailabilityZones": "us-east-1a, us-east-1f",
					},
					SourceVolumeId: "vol-test",
				}
				expSnapshot := &csi.Snapshot{
					ReadyToUse: true,
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
					},
				}

				expOutput := &ec2.EnableFastSnapshotRestoresOutput{
					Successful: []types.EnableFastSnapshotRestoreSuccessItem{{
						AvailabilityZone: aws.String("us-east-1a,us-east-1f"),
						SnapshotId:       aws.String("snap-test-id")}},
					Unsuccessful: []types.EnableFastSnapshotRestoreErrorItem{},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().AvailabilityZones(gomock.Eq(ctx)).Return(nil, errors.New("error describing availability zones")).MinTimes(1)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil).MinTimes(1)
				mockCloud.EXPECT().EnableFastSnapshotRestores(gomock.Eq(ctx), gomock.Eq([]string{"us-east-1a", "us-east-1f"}), gomock.Eq(mockSnapshot.SnapshotID)).Return(expOutput, nil).MinTimes(1)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if snap := resp.GetSnapshot(); snap == nil {
					t.Fatalf("Expected snapshot %v, got nil", expSnapshot)
				}
			},
		},
		{
			name: "fail with EnableFastSnapshotRestore - call to enable FSR failed",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"fastSnapshotRestoreAvailabilityZones": "us-west-1a, us-east-1f",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
					},
				}
				expOutput := &ec2.EnableFastSnapshotRestoresOutput{
					Successful: []types.EnableFastSnapshotRestoreSuccessItem{},
					Unsuccessful: []types.EnableFastSnapshotRestoreErrorItem{{
						SnapshotId: aws.String("snap-test-id"),
						FastSnapshotRestoreStateErrors: []types.EnableFastSnapshotRestoreStateErrorItem{
							{
								AvailabilityZone: aws.String("us-west-1a,us-east-1f"),
								Error: &types.EnableFastSnapshotRestoreStateError{
									Message: aws.String("failed to create fast snapshot restore"),
								}},
						},
					}},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().AvailabilityZones(gomock.Eq(ctx)).Return(nil, errors.New("error describing availability zones")).MinTimes(1)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil).MinTimes(1)
				mockCloud.EXPECT().EnableFastSnapshotRestores(gomock.Eq(ctx), gomock.Eq([]string{"us-west-1a", "us-east-1f"}), gomock.Eq(mockSnapshot.SnapshotID)).
					Return(expOutput, errors.New("Failed to create Fast Snapshot Restores")).MinTimes(1)
				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq(mockSnapshot.SnapshotID)).Return(true, nil).MinTimes(1)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err == nil {
					t.Fatalf("Expected error, got nil")
				}
			},
		},
		{
			name: "fail with EnableFastSnapshotRestore - invalid availability zones",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"fastSnapshotRestoreAvailabilityZones": "invalid-az, us-east-1b",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().AvailabilityZones(gomock.Eq(ctx)).Return(map[string]struct{}{
					"us-east-1a": {}, "us-east-1b": {}}, nil).MinTimes(1)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err == nil {
					t.Fatalf("Expected error, got nil")
				}
			},
		},
		{
			name: "fail with EnableFastSnapshotRestore",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)

				req := &csi.CreateSnapshotRequest{
					Name: snapshotName,
					Parameters: map[string]string{
						"fastSnapshotRestoreAvailabilityZones": "us-east-1a, us-east-1f",
					},
					SourceVolumeId: "vol-test",
				}

				ctx := t.Context()
				mockSnapshot := &cloud.Snapshot{
					SnapshotID:     fmt.Sprintf("snapshot-%d", rand.New(rand.NewSource(time.Now().UnixNano())).Uint64()),
					SourceVolumeID: req.GetSourceVolumeId(),
					Size:           1,
					CreationTime:   time.Now(),
				}
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
					},
				}

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().AvailabilityZones(gomock.Eq(ctx)).Return(map[string]struct{}{
					"us-east-1a": {}, "us-east-1f": {}}, nil).MinTimes(1)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(mockSnapshot, nil).MinTimes(1)
				mockCloud.EXPECT().EnableFastSnapshotRestores(gomock.Eq(ctx), gomock.Eq([]string{"us-east-1a", "us-east-1f"}),
					gomock.Eq(mockSnapshot.SnapshotID)).Return(nil, errors.New("error")).MinTimes(1)
				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq(mockSnapshot.SnapshotID)).Return(true, nil).MinTimes(1)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateSnapshot(t.Context(), req)
				if err == nil {
					t.Fatalf("Expected error, got nil")
				}
			},
		},
		{
			name: "fail with ResourceExhausted on SnapshotLimitExceeded",
			testFunc: func(t *testing.T) {
				t.Helper()
				const (
					snapshotName = "test-snapshot"
				)
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: "vol-test",
				}

				snapshotOptions := &cloud.SnapshotOptions{
					Tags: map[string]string{
						cloud.SnapshotNameTagKey: snapshotName,
						cloud.AwsEbsDriverTagKey: isManagedByDriver,
					},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				ctx := t.Context()
				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByName(gomock.Eq(ctx), gomock.Eq(req.GetName())).Return(nil, cloud.ErrNotFound).MinTimes(1)
				mockCloud.EXPECT().CreateSnapshot(gomock.Eq(ctx), gomock.Eq(req.GetSourceVolumeId()), gomock.Eq(snapshotOptions)).Return(nil, cloud.ErrLimitExceeded).Times(1)

				inFlight := internal.NewInFlight()

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: inFlight,
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(ctx, req)

				checkExpectedErrorCode(t, err, codes.ResourceExhausted)
			},
		},
		{
			name: "fail with node-local volume",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateSnapshotRequest{
					Name:           "test-snapshot",
					Parameters:     nil,
					SourceVolumeId: NodeLocalVolumeHandlePrefix + "dev/xvdf",
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}
				_, err := awsDriver.CreateSnapshot(t.Context(), req)

				checkExpectedErrorCode(t, err, codes.InvalidArgument)
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestDeleteSnapshot(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				req := &csi.DeleteSnapshotRequest{
					SnapshotId: "xxx",
				}

				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq("xxx")).Return(true, nil)
				if _, err := awsDriver.DeleteSnapshot(ctx, req); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			},
		},
		{
			name: "success not found",
			testFunc: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockCloud := cloud.NewMockCloud(mockCtl)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				req := &csi.DeleteSnapshotRequest{
					SnapshotId: "xxx",
				}

				mockCloud.EXPECT().DeleteSnapshot(gomock.Eq(ctx), gomock.Eq("xxx")).Return(false, cloud.ErrNotFound)
				if _, err := awsDriver.DeleteSnapshot(ctx, req); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			},
		},
		{
			name: "fail with another request in-flight",
			testFunc: func(t *testing.T) {
				t.Helper()
				ctx := t.Context()

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)

				req := &csi.DeleteSnapshotRequest{
					SnapshotId: "test-snapshotID",
				}
				inFlight := internal.NewInFlight()
				inFlight.Insert(req.GetSnapshotId())
				defer inFlight.Delete(req.GetSnapshotId())

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: inFlight,
					options:  &Options{},
				}

				_, err := awsDriver.DeleteSnapshot(ctx, req)

				checkExpectedErrorCode(t, err, codes.Aborted)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestListSnapshots(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success normal",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{}
				mockCloudSnapshotsResponse := &cloud.ListSnapshotsResponse{
					Snapshots: []*cloud.Snapshot{
						{
							SnapshotID:     "snapshot-1",
							SourceVolumeID: "test-vol",
							Size:           1,
							CreationTime:   time.Now(),
						},
						{
							SnapshotID:     "snapshot-2",
							SourceVolumeID: "test-vol",
							Size:           1,
							CreationTime:   time.Now(),
						},
					},
					NextToken: "",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().ListSnapshots(gomock.Eq(ctx), gomock.Eq(""), gomock.Eq(int32(0)), gomock.Eq("")).Return(mockCloudSnapshotsResponse, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.ListSnapshots(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if len(resp.GetEntries()) != len(mockCloudSnapshotsResponse.Snapshots) {
					t.Fatalf("Expected %d entries, got %d", len(mockCloudSnapshotsResponse.Snapshots), len(resp.GetEntries()))
				}
			},
		},
		{
			name: "success no snapshots",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{}
				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().ListSnapshots(gomock.Eq(ctx), gomock.Eq(""), gomock.Eq(int32(0)), gomock.Eq("")).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.ListSnapshots(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if !reflect.DeepEqual(resp, &csi.ListSnapshotsResponse{}) {
					t.Fatalf("Expected empty response, got %+v", resp)
				}
			},
		},
		{
			name: "success snapshot ID",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{
					SnapshotId: "snapshot-1",
				}
				mockCloudSnapshotsResponse := &cloud.Snapshot{
					SnapshotID:     "snapshot-1",
					SourceVolumeID: "test-vol",
					Size:           1,
					CreationTime:   time.Now(),
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByID(gomock.Eq(ctx), gomock.Eq("snapshot-1")).Return(mockCloudSnapshotsResponse, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.ListSnapshots(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if len(resp.GetEntries()) != 1 {
					t.Fatalf("Expected %d entry, got %d", 1, len(resp.GetEntries()))
				}
			},
		},
		{
			name: "success snapshot ID not found",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{
					SnapshotId: "snapshot-1",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByID(gomock.Eq(ctx), gomock.Eq("snapshot-1")).Return(nil, cloud.ErrNotFound)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.ListSnapshots(t.Context(), req)
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				if !reflect.DeepEqual(resp, &csi.ListSnapshotsResponse{}) {
					t.Fatalf("Expected empty response, got %+v", resp)
				}
			},
		},
		{
			name: "fail snapshot ID multiple found",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{
					SnapshotId: "snapshot-1",
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().GetSnapshotByID(gomock.Eq(ctx), gomock.Eq("snapshot-1")).Return(nil, cloud.ErrMultiSnapshots)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.ListSnapshots(t.Context(), req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.Internal {
						t.Fatalf("Expected error code %d, got %d message %s", codes.Internal, srvErr.Code(), srvErr.Message())
					}
				} else {
					t.Fatalf("Expected error code %d, got no error", codes.Internal)
				}
			},
		},
		{
			name: "fail 0 < MaxEntries < 5",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.ListSnapshotsRequest{
					MaxEntries: 4,
				}

				ctx := t.Context()
				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().ListSnapshots(gomock.Eq(ctx), gomock.Eq(""), gomock.Eq(int32(4)), gomock.Eq("")).Return(nil, cloud.ErrInvalidMaxResults)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				if _, err := awsDriver.ListSnapshots(t.Context(), req); err != nil {
					srvErr, ok := status.FromError(err)
					if !ok {
						t.Fatalf("Could not get error status code from error: %v", srvErr)
					}
					if srvErr.Code() != codes.InvalidArgument {
						t.Fatalf("Expected error code %d, got %d message %s", codes.InvalidArgument, srvErr.Code(), srvErr.Message())
					}
				} else {
					t.Fatalf("Expected error code %d, got no error", codes.InvalidArgument)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestControllerPublishVolume(t *testing.T) {
	stdVolCap := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}

	testCases := []struct {
		name             string
		volumeID         string
		nodeID           string
		volumeCapability *csi.VolumeCapability
		volumeContext    map[string]string
		mockAttach       func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string)
		expResp          *csi.ControllerPublishVolumeResponse
		errorCode        codes.Code
		setupFunc        func(ControllerService *ControllerService)
	}{
		{
			name:             "AttachDisk successfully with valid volume ID, node ID, and volume capability",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), volumeID, gomock.Eq(nodeID), false).Return(expDevicePath, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "Skip Multi-AZ check for known single-AZ volume",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			volumeContext:    map[string]string{IsMultiAZKey: "false"},
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), volumeID, gomock.Eq(nodeID), true).Return(expDevicePath, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "Check marked Multi-AZ volume",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			volumeContext:    map[string]string{IsMultiAZKey: "true"},
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), volumeID, gomock.Eq(nodeID), false).Return(expDevicePath, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "ResourceExhausted error when attachment limit is exceeded",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return("", cloud.ErrLimitExceeded)
			},
			errorCode: codes.ResourceExhausted,
		},
		{
			name:             "InvalidArgument error when the volume cannot attach in the node AZ",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return("", cloud.ErrInvalidArgument)
			},
			errorCode: codes.InvalidArgument,
		},
		{
			name:             "AttachDisk when volume is already attached to the node",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return(expDevicePath, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "Success after restored volume is initialized if blockAttachUntilInitialized set",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			volumeContext:    map[string]string{BlockAttachUntilInitializedKey: trueStr},
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return(expDevicePath, nil)
				mockCloud.EXPECT().IsVolumeInitialized(gomock.Eq(ctx), gomock.Eq(volumeID)).Return(true, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "Success after restored volume is not initialized then initialized when blockAttachUntilInitialized set",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			volumeContext:    map[string]string{BlockAttachUntilInitializedKey: trueStr},
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return(expDevicePath, nil)
				mockCloud.EXPECT().IsVolumeInitialized(gomock.Eq(ctx), gomock.Eq(volumeID)).Return(false, nil)
				mockCloud.EXPECT().IsVolumeInitialized(gomock.Eq(ctx), gomock.Eq(volumeID)).Return(true, nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.OK,
		},
		{
			name:             "Fail ControllerPublishVolume if volume has no initialization-state status",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			volumeContext:    map[string]string{BlockAttachUntilInitializedKey: trueStr},
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return(expDevicePath, nil)
				mockCloud.EXPECT().IsVolumeInitialized(gomock.Eq(ctx), gomock.Eq(volumeID)).Return(false, errors.New("test no volume status for initialization-state"))
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: expDevicePath},
			},
			errorCode: codes.Internal,
		},
		{
			name:             "Invalid argument error when no VolumeId provided",
			volumeID:         "",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			errorCode:        codes.InvalidArgument,
		},
		{
			name:             "Invalid argument error when no NodeId provided",
			volumeID:         "vol-test",
			nodeID:           "",
			volumeCapability: stdVolCap,
			errorCode:        codes.InvalidArgument,
		},
		{
			name:      "Invalid argument error when no VolumeCapability provided",
			volumeID:  "vol-test",
			nodeID:    expInstanceID,
			errorCode: codes.InvalidArgument,
		},
		{
			name:     "Invalid argument error when invalid VolumeCapability provided",
			volumeID: "vol-test",
			nodeID:   expInstanceID,
			volumeCapability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_UNKNOWN,
				},
			},
			errorCode: codes.InvalidArgument,
		},
		{
			name:             "Internal error when AttachDisk fails",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return("", status.Error(codes.Internal, "test error"))
			},
			errorCode: codes.Internal,
		},
		{
			name:             "Fail when node does not exist",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(nodeID), false).Return("", status.Error(codes.Internal, "test error"))
			},
			errorCode: codes.Internal,
		},
		{
			name:             "Fail when volume does not exist",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().AttachDisk(gomock.Eq(ctx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return("", status.Error(codes.Internal, "volume not found"))
			},
			errorCode: codes.Internal,
		},
		{
			name:             "Aborted error when AttachDisk operation already in-flight",
			volumeID:         "vol-test",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
			},
			errorCode: codes.Aborted,
			setupFunc: func(ControllerService *ControllerService) {
				ControllerService.inFlight.Insert("vol-test" + expInstanceID)
			},
		},
		{
			name:             "Success with node-local volume",
			volumeID:         NodeLocalVolumeHandlePrefix + "dev/xvdf",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().GetVolumeIDByNodeAndDevice(gomock.Eq(ctx), gomock.Eq(expInstanceID), gomock.Eq("/dev/xvdf")).Return("vol-real", nil)
			},
			expResp: &csi.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{DevicePathKey: "/dev/xvdf", VolumeIDKey: "vol-real"},
			},
			errorCode: codes.OK,
			setupFunc: func(ControllerService *ControllerService) {
				ControllerService.options.EnableNodeLocalVolumes = true
			},
		},
		{
			name:             "Fail with node-local volume invalid format",
			volumeID:         NodeLocalVolumeHandlePrefix,
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			errorCode:        codes.InvalidArgument,
			setupFunc: func(ControllerService *ControllerService) {
				ControllerService.options.EnableNodeLocalVolumes = true
			},
		},
		{
			name:             "Fail with node-local volume not found",
			volumeID:         NodeLocalVolumeHandlePrefix + "dev/xvdf",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			mockAttach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().GetVolumeIDByNodeAndDevice(gomock.Eq(ctx), gomock.Eq(expInstanceID), gomock.Eq("/dev/xvdf")).Return("", cloud.ErrNotFound)
			},
			errorCode: codes.NotFound,
			setupFunc: func(ControllerService *ControllerService) {
				ControllerService.options.EnableNodeLocalVolumes = true
			},
		},
		{
			name:             "Fail with node-local volume when feature disabled",
			volumeID:         NodeLocalVolumeHandlePrefix + "dev/xvdf",
			nodeID:           expInstanceID,
			volumeCapability: stdVolCap,
			errorCode:        codes.InvalidArgument,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.ControllerPublishVolumeRequest{
				NodeId:           tc.nodeID,
				VolumeCapability: tc.volumeCapability,
				VolumeId:         tc.volumeID,
				VolumeContext:    tc.volumeContext,
			}
			ctx := t.Context()

			awsDriver, mockCtl, mockCloud := createControllerService(t)
			defer mockCtl.Finish()

			if tc.setupFunc != nil {
				tc.setupFunc(&awsDriver)
			}

			if tc.mockAttach != nil {
				tc.mockAttach(mockCloud, ctx, req.GetVolumeId(), req.GetNodeId())
			}

			resp, err := awsDriver.ControllerPublishVolume(ctx, req)
			if tc.errorCode != codes.OK {
				assert.Equal(t, tc.errorCode, status.Code(err))
				assert.Nil(t, resp)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, resp)
				assert.Equal(t, tc.expResp, resp)
			}
		})
	}
}

func TestControllerUnpublishVolume(t *testing.T) {
	testCases := []struct {
		name       string
		volumeID   string
		nodeID     string
		errorCode  codes.Code
		mockDetach func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string)
		expResp    *csi.ControllerUnpublishVolumeResponse
		setupFunc  func(driver *ControllerService)
	}{
		{
			name:      "DetachDisk successfully with valid volume ID and node ID",
			volumeID:  "vol-test",
			nodeID:    expInstanceID,
			errorCode: codes.OK,
			mockDetach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().DetachDisk(gomock.Eq(ctx), volumeID, nodeID).Return(nil)
			},
			expResp: &csi.ControllerUnpublishVolumeResponse{},
		},
		{
			name:      "Return success when volume not found during DetachDisk operation",
			volumeID:  "vol-not-found",
			nodeID:    expInstanceID,
			errorCode: codes.OK,
			mockDetach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().DetachDisk(gomock.Eq(ctx), volumeID, nodeID).Return(cloud.ErrNotFound)
			},
			expResp: &csi.ControllerUnpublishVolumeResponse{},
		},
		{
			name:      "Invalid argument error when no VolumeId provided",
			volumeID:  "",
			nodeID:    expInstanceID,
			errorCode: codes.InvalidArgument,
		},
		{
			name:      "Invalid argument error when no NodeId provided",
			volumeID:  "vol-test",
			nodeID:    "",
			errorCode: codes.InvalidArgument,
		},
		{
			name:      "Internal error when DetachDisk operation fails",
			volumeID:  "vol-test",
			nodeID:    expInstanceID,
			errorCode: codes.Internal,
			mockDetach: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string, nodeID string) {
				mockCloud.EXPECT().DetachDisk(gomock.Eq(ctx), volumeID, nodeID).Return(errors.New("test error"))
			},
		},
		{
			name:      "Aborted error when operation already in-flight",
			volumeID:  "vol-test",
			nodeID:    expInstanceID,
			errorCode: codes.Aborted,
			setupFunc: func(driver *ControllerService) {
				driver.inFlight.Insert("vol-test" + expInstanceID)
			},
		},
		{
			name:      "Success with node-local volume skips detach",
			volumeID:  NodeLocalVolumeHandlePrefix + "dev/xvdf",
			nodeID:    expInstanceID,
			errorCode: codes.OK,
			expResp:   &csi.ControllerUnpublishVolumeResponse{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.ControllerUnpublishVolumeRequest{
				NodeId:   tc.nodeID,
				VolumeId: tc.volumeID,
			}

			ctx := t.Context()

			awsDriver, mockCtl, mockCloud := createControllerService(t)
			defer mockCtl.Finish()

			if tc.setupFunc != nil {
				tc.setupFunc(&awsDriver)
			}

			if tc.mockDetach != nil {
				tc.mockDetach(mockCloud, ctx, req.GetVolumeId(), req.GetNodeId())
			}

			resp, err := awsDriver.ControllerUnpublishVolume(ctx, req)
			if tc.errorCode != codes.OK {
				assert.Equal(t, tc.errorCode, status.Code(err))
				assert.Nil(t, resp)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, resp)
				assert.Equal(t, tc.expResp, resp)
			}
		})
	}
}

func TestControllerUnpublishVolumeAfterPublishDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		volumeID := "vol-test"
		awsDriver, _, mockCloud := createControllerService(t)
		publishCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		mockCloud.EXPECT().AttachDisk(gomock.Eq(publishCtx), gomock.Eq(volumeID), gomock.Eq(expInstanceID), false).Return(expDevicePath, nil)
		// The volume never finishes initializing, so the attach waits until its deadline passes.
		mockCloud.EXPECT().IsVolumeInitialized(gomock.Eq(publishCtx), gomock.Eq(volumeID)).DoAndReturn(func(ctx context.Context, _ string) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		})
		mockCloud.EXPECT().DetachDisk(testutil.AnyContext(), gomock.Eq(volumeID), gomock.Eq(expInstanceID)).Return(nil)

		publishErr := make(chan error, 1)
		go func() {
			var err error
			// Send from a defer so a gomock failure here fails the test instead of deadlocking it.
			defer func() { publishErr <- err }()
			_, err = awsDriver.ControllerPublishVolume(publishCtx, &csi.ControllerPublishVolumeRequest{
				VolumeId: volumeID,
				NodeId:   expInstanceID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				},
				VolumeContext: map[string]string{BlockAttachUntilInitializedKey: trueStr},
			})
		}()
		synctest.Wait()

		unpublishReq := &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: expInstanceID}
		_, err := awsDriver.ControllerUnpublishVolume(t.Context(), unpublishReq)
		assert.Equal(t, codes.Aborted, status.Code(err), "detach should be rejected with Aborted while the attach is running")

		require.Equal(t, codes.Internal, status.Code(<-publishErr))
		_, err = awsDriver.ControllerUnpublishVolume(t.Context(), unpublishReq)
		require.NoError(t, err)
	})
}

func TestControllerExpandVolume(t *testing.T) {
	testCases := []struct {
		name     string
		req      *csi.ControllerExpandVolumeRequest
		newSize  int32
		expResp  *csi.ControllerExpandVolumeResponse
		expError bool
	}{
		{
			name: "success normal",
			req: &csi.ControllerExpandVolumeRequest{
				VolumeId: "vol-test",
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5 * util.GiB,
				},
			},
			expResp: &csi.ControllerExpandVolumeResponse{
				CapacityBytes: 5 * util.GiB,
			},
		},
		{
			name:     "fail empty request",
			req:      &csi.ControllerExpandVolumeRequest{},
			expError: true,
		},
		{
			name: "fail exceeds limit after round up",
			req: &csi.ControllerExpandVolumeRequest{
				VolumeId: "vol-test",
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5*util.GiB + 1, // should round up to 6 GiB
					LimitBytes:    5 * util.GiB,
				},
			},
			expError: true,
		},
		{
			name: "fail node-local volume cannot be expanded",
			req: &csi.ControllerExpandVolumeRequest{
				VolumeId: NodeLocalVolumeHandlePrefix + "dev/xvdf",
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5 * util.GiB,
				},
			},
			expError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mockCtl := gomock.NewController(t)
			defer mockCtl.Finish()

			var retSizeGiB int32
			if tc.newSize != 0 {
				retSizeGiB = tc.newSize
			} else {
				retSizeGiB = util.BytesToGiB(tc.req.GetCapacityRange().GetRequiredBytes())
			}

			mockCloud := cloud.NewMockCloud(mockCtl)
			mockCloud.EXPECT().GetDiskByID(testutil.AnyContext(), gomock.Eq(tc.req.GetVolumeId())).AnyTimes()
			//nolint:forbidigo // This function is called multiple times in a way that is difficult to fix. TODO: Refactor this test to remove gomock.AssignableToTypeOf().
			mockCloud.EXPECT().ResizeOrModifyDisk(testutil.AnyContext(), gomock.Eq(tc.req.GetVolumeId()), gomock.Eq(util.GiBToBytes(retSizeGiB)), gomock.AssignableToTypeOf(&cloud.ModifyDiskOptions{})).Return(retSizeGiB, nil).AnyTimes()

			awsDriver := ControllerService{
				cloud:                 mockCloud,
				inFlight:              internal.NewInFlight(),
				options:               &Options{},
				modifyVolumeCoalescer: newModifyVolumeCoalescer(mockCloud, &Options{}),
			}

			resp, err := awsDriver.ControllerExpandVolume(ctx, tc.req)
			if err != nil {
				srvErr, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from error: %v", srvErr)
				}
				if !tc.expError {
					t.Fatalf("Unexpected error: %v", err)
				}
			} else if tc.expError {
				t.Fatalf("Expected error from ControllerExpandVolume, got nothing")
			}

			sizeGiB := util.BytesToGiB(resp.GetCapacityBytes())
			expSizeGiB := util.BytesToGiB(tc.expResp.GetCapacityBytes())
			if sizeGiB != expSizeGiB {
				t.Fatalf("Expected size %d GiB, got %d GiB", expSizeGiB, sizeGiB)
			}
		})
	}
}

func TestControllerModifyVolume(t *testing.T) {
	testCases := []struct {
		name     string
		req      *csi.ControllerModifyVolumeRequest
		mockFunc func(mockCloud *cloud.MockCloud)
		expError bool
	}{
		{
			name: "fail node-local volume cannot be modified",
			req: &csi.ControllerModifyVolumeRequest{
				VolumeId: NodeLocalVolumeHandlePrefix + "dev/xvdf",
				MutableParameters: map[string]string{
					"iops": "4000",
				},
			},
			expError: true,
		},
		{
			name: "success modifying only TrimOnAttach",
			req: &csi.ControllerModifyVolumeRequest{
				VolumeId: "vol-test",
				MutableParameters: map[string]string{
					ModificationKeyTrimOnAttach: "enabled",
				},
			},
			mockFunc: func(mockCloud *cloud.MockCloud) {
				mockCloud.EXPECT().ResizeOrModifyDisk(testutil.AnyContext(), gomock.Eq("vol-test"), gomock.Eq(int64(0)),
					gomock.Eq(&cloud.ModifyDiskOptions{TrimOnAttach: "enabled"})).Return(int32(1), nil)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mockCtl := gomock.NewController(t)
			defer mockCtl.Finish()

			mockCloud := cloud.NewMockCloud(mockCtl)
			if tc.mockFunc != nil {
				tc.mockFunc(mockCloud)
			}

			awsDriver := ControllerService{
				cloud:                 mockCloud,
				inFlight:              internal.NewInFlight(),
				options:               &Options{},
				modifyVolumeCoalescer: newModifyVolumeCoalescer(mockCloud, &Options{}),
			}

			_, err := awsDriver.ControllerModifyVolume(ctx, tc.req)
			if tc.expError {
				require.Error(t, err)
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateVolumeCapabilities(t *testing.T) {
	stdVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}
	multiWriterVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Block{
				Block: &csi.VolumeCapability_BlockVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		},
	}

	testCases := []struct {
		name      string
		volumeID  string
		volCaps   []*csi.VolumeCapability
		setupFunc func(*ControllerService)
		mockFunc  func(*cloud.MockCloud, context.Context, string)
		expected  bool
	}{
		{
			name:     "Success with regular volume",
			volumeID: "vol-test",
			volCaps:  stdVolCap,
			mockFunc: func(mockCloud *cloud.MockCloud, ctx context.Context, volumeID string) {
				mockCloud.EXPECT().GetDiskByID(gomock.Eq(ctx), gomock.Eq(volumeID)).Return(&cloud.Disk{}, nil)
			},
			expected: true,
		},
		{
			name:     "Success with node-local volume and RWO",
			volumeID: NodeLocalVolumeHandlePrefix + "dev/xvdf",
			volCaps:  stdVolCap,
			expected: true,
		},
		{
			name:     "Success with node-local volume and RWX",
			volumeID: NodeLocalVolumeHandlePrefix + "dev/xvdf",
			volCaps:  multiWriterVolCap,
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           tc.volumeID,
				VolumeCapabilities: tc.volCaps,
			}
			ctx := t.Context()

			awsDriver, mockCtl, mockCloud := createControllerService(t)
			defer mockCtl.Finish()

			if tc.setupFunc != nil {
				tc.setupFunc(&awsDriver)
			}

			if tc.mockFunc != nil {
				tc.mockFunc(mockCloud, ctx, req.GetVolumeId())
			}

			resp, err := awsDriver.ValidateVolumeCapabilities(ctx, req)
			require.NoError(t, err)
			if tc.expected {
				assert.NotNil(t, resp.GetConfirmed())
			} else {
				assert.Nil(t, resp.GetConfirmed())
			}
		})
	}
}

func TestIsNodeLocalVolume(t *testing.T) {
	testCases := []struct {
		name     string
		volumeID string
		expected bool
	}{
		{"Regular volume", "vol-test", false},
		{"Node-local volume", NodeLocalVolumeHandlePrefix + "dev/xvdf", true},
		{"Empty string", "", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := isNodeLocalVolume(tc.volumeID)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestIsValidCapabilityForNodeLocal(t *testing.T) {
	testCases := []struct {
		name       string
		accessMode csi.VolumeCapability_AccessMode_Mode
		expected   bool
	}{
		{"SINGLE_NODE_WRITER", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER, true},
		{"MULTI_NODE_MULTI_WRITER", csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, true},
		{"SINGLE_NODE_READER_ONLY", csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, false},
		{"MULTI_NODE_READER_ONLY", csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY, false},
		{"MULTI_NODE_SINGLE_WRITER", csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			volCap := &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: tc.accessMode,
				},
			}
			result := isValidCapabilityForNodeLocal(volCap)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestControllerGetCapabilities(t *testing.T) {
	awsDriver, _, _ := createControllerService(t)

	resp, err := awsDriver.ControllerGetCapabilities(t.Context(), &csi.ControllerGetCapabilitiesRequest{})
	require.NoError(t, err)

	caps := []csi.ControllerServiceCapability_RPC_Type{}
	for _, capability := range resp.GetCapabilities() {
		caps = append(caps, capability.GetRpc().GetType())
	}
	assert.Equal(t, []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_VOLUME_HEALTH,
		csi.ControllerServiceCapability_RPC_LIST_VOLUME_HEALTH,
	}, caps)
}

// Volume statuses returned by EC2 DescribeVolumeStatus. Unless noted otherwise, they were captured in us-west-2 for
// volumes attached to c5.large nodes, before, during and after an AWS FIS aws:ebs:pause-volume-io experiment that
// paused their I/O for 10 minutes.
var (
	// A new gp3 volume, before its first I/O performance check.
	gp3NewVolumeStatus = types.VolumeStatusItem{
		Actions:            []types.VolumeStatusAction{},
		AvailabilityZone:   aws.String("us-west-2a"),
		AvailabilityZoneId: aws.String("usw2-az2"),
		Events:             []types.VolumeStatusEvent{},
		VolumeId:           aws.String("vol-041d64aaa8be8ddb4"),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("no-data-available")},
			},
			Status: types.VolumeStatusInfoStatusInsufficientData,
		},
	}
	// The same gp3 volume four minutes into the pause.
	gp3PausedVolumeStatus = types.VolumeStatusItem{
		Actions:            []types.VolumeStatusAction{},
		AvailabilityZone:   aws.String("us-west-2a"),
		AvailabilityZoneId: aws.String("usw2-az2"),
		Events: []types.VolumeStatusEvent{
			{
				Description: aws.String("I/O throughput (0%) is severely impacted"),
				EventId:     aws.String("evol-13428613"),
				EventType:   aws.String("io-performance:stalled"),
				NotBefore:   aws.Time(time.Date(2026, 10, 21, 16, 51, 42, 0, time.UTC)),
			},
		},
		VolumeId: aws.String("vol-041d64aaa8be8ddb4"),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("stalled")},
			},
			Status: types.VolumeStatusInfoStatusImpaired,
		},
	}
	// The same gp3 volume after the pause. The ended event keeps its io-performance:stalled type.
	gp3RecoveredVolumeStatus = types.VolumeStatusItem{
		Actions:            []types.VolumeStatusAction{},
		AvailabilityZone:   aws.String("us-west-2a"),
		AvailabilityZoneId: aws.String("usw2-az2"),
		Events: []types.VolumeStatusEvent{
			{
				Description: aws.String("I/O throughput (> 90%) is as expected"),
				EventId:     aws.String("evol-e6730ad8"),
				EventType:   aws.String("io-performance:stalled"),
				NotAfter:    aws.Time(time.Date(2026, 10, 21, 17, 1, 42, 0, time.UTC)),
				NotBefore:   aws.Time(time.Date(2026, 10, 21, 16, 51, 42, 0, time.UTC)),
			},
		},
		VolumeId: aws.String("vol-041d64aaa8be8ddb4"),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("normal")},
			},
			Status: types.VolumeStatusInfoStatusOk,
		},
	}
	// A gp2 volume four minutes into the same pause. gp2 has no I/O performance check, so nothing changes.
	gp2PausedVolumeStatus = types.VolumeStatusItem{
		Actions:            []types.VolumeStatusAction{},
		AvailabilityZone:   aws.String("us-west-2a"),
		AvailabilityZoneId: aws.String("usw2-az2"),
		Events:             []types.VolumeStatusEvent{},
		VolumeId:           aws.String("vol-0ede047266c04ca29"),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("not-applicable")},
			},
			Status: types.VolumeStatusInfoStatusOk,
		},
	}
	// The impaired volume from the example response in the EC2 DescribeVolumeStatus API reference. FIS can't make the
	// io-enabled check fail.
	ioDisabledVolumeStatus = types.VolumeStatusItem{
		Actions: []types.VolumeStatusAction{
			{
				Code:        aws.String("enable-volume-io"),
				Description: aws.String("THIS IS AN EXAMPLE"),
				EventId:     aws.String("evol-61a54008"),
				EventType:   aws.String("potential-data-inconsistency"),
			},
		},
		AvailabilityZone: aws.String("us-east-1d"),
		Events: []types.VolumeStatusEvent{
			{
				Description: aws.String("THIS IS AN EXAMPLE"),
				EventId:     aws.String("evol-61a54008"),
				EventType:   aws.String("potential-data-inconsistency"),
				NotAfter:    aws.Time(time.Date(2011, 12, 1, 15, 0, 0, 0, time.UTC)),
				NotBefore:   aws.Time(time.Date(2011, 12, 1, 14, 0, 0, 0, time.UTC)),
			},
		},
		VolumeId: aws.String("vol-1234567890abcdef1"),
		VolumeStatus: &types.VolumeStatusInfo{
			Details: []types.VolumeStatusDetails{
				{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("failed")},
			},
			Status: types.VolumeStatusInfoStatusImpaired,
		},
	}

	ioDisabledHealthStatus = &csi.VolumeHealth_VolumeHealthEntry{
		Status:  csi.VolumeHealthErrorType_INACCESSIBLE,
		Reason:  "IODisabled",
		Message: "I/O to the volume is disabled (EC2 volume status check io-enabled: failed)",
	}
	ioPerformanceStalledHealthStatus = &csi.VolumeHealth_VolumeHealthEntry{
		Status:  csi.VolumeHealthErrorType_INACCESSIBLE,
		Reason:  "IOPerformanceStalled",
		Message: "I/O to the volume is stalled (EC2 volume status check io-performance: stalled)",
	}
	ioPerformanceSeverelyDegradedHealthStatus = &csi.VolumeHealth_VolumeHealthEntry{
		Status:  csi.VolumeHealthErrorType_DEGRADED,
		Reason:  "IOPerformanceSeverelyDegraded",
		Message: "I/O performance is severely degraded (EC2 volume status check io-performance: severely-degraded)",
	}
	ioPerformanceDegradedHealthStatus = &csi.VolumeHealth_VolumeHealthEntry{
		Status:  csi.VolumeHealthErrorType_DEGRADED,
		Reason:  "IOPerformanceDegraded",
		Message: "I/O performance is degraded (EC2 volume status check io-performance: degraded)",
	}
)

// volumeStatusWithDetails returns a copy of volumeStatus with the given status and status check results.
func volumeStatusWithDetails(volumeStatus types.VolumeStatusItem, status types.VolumeStatusInfoStatus, details ...types.VolumeStatusDetails) types.VolumeStatusItem {
	volumeStatus.VolumeStatus = &types.VolumeStatusInfo{
		Details: details,
		Status:  status,
	}
	return volumeStatus
}

func TestVolumeHealthStatuses(t *testing.T) {
	testCases := []struct {
		name                   string
		volumeStatus           types.VolumeStatusItem
		expectedHealthStatuses []*csi.VolumeHealth_VolumeHealthEntry
	}{
		{
			name:         "volume without status",
			volumeStatus: types.VolumeStatusItem{VolumeId: aws.String("vol-041d64aaa8be8ddb4")},
		},
		{
			name:         "new gp3 volume",
			volumeStatus: gp3NewVolumeStatus,
		},
		{
			name:                   "gp3 volume with paused I/O",
			volumeStatus:           gp3PausedVolumeStatus,
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceStalledHealthStatus},
		},
		{
			name:         "gp3 volume after paused I/O",
			volumeStatus: gp3RecoveredVolumeStatus,
		},
		{
			name:         "gp2 volume with paused I/O",
			volumeStatus: gp2PausedVolumeStatus,
		},
		{
			name:                   "volume with disabled I/O",
			volumeStatus:           ioDisabledVolumeStatus,
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioDisabledHealthStatus},
		},
		// The cases below use documented status check results that EC2 didn't return in the FIS experiments.
		{
			name: "volume with severely degraded I/O performance",
			volumeStatus: volumeStatusWithDetails(gp3PausedVolumeStatus, types.VolumeStatusInfoStatusWarning,
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("severely-degraded")},
			),
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceSeverelyDegradedHealthStatus},
		},
		{
			name: "volume with degraded I/O performance",
			volumeStatus: volumeStatusWithDetails(gp3PausedVolumeStatus, types.VolumeStatusInfoStatusWarning,
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("degraded")},
			),
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceDegradedHealthStatus},
		},
		{
			name: "volume with disabled and stalled I/O",
			volumeStatus: volumeStatusWithDetails(gp3PausedVolumeStatus, types.VolumeStatusInfoStatusImpaired,
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("failed")},
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("stalled")},
			),
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioDisabledHealthStatus, ioPerformanceStalledHealthStatus},
		},
		{
			name: "initializing volume with degraded I/O performance",
			volumeStatus: volumeStatusWithDetails(gp3NewVolumeStatus, types.VolumeStatusInfoStatusWarning,
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoEnabled, Status: aws.String("passed")},
				types.VolumeStatusDetails{Name: types.VolumeStatusNameIoPerformance, Status: aws.String("degraded")},
				types.VolumeStatusDetails{Name: types.VolumeStatusNameInitializationState, Status: aws.String("initializing")},
			),
			expectedHealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceDegradedHealthStatus},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			healthStatuses := volumeHealthStatuses(&tc.volumeStatus)
			if diff := cmp.Diff(tc.expectedHealthStatuses, healthStatuses, protocmp.Transform()); diff != "" {
				t.Fatalf("volumeHealthStatuses() returned unexpected health statuses (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVolumeHealthStatusFields(t *testing.T) {
	// The CO writes the reason and message to pvc.status.healthStatus, where the API server rejects a reason that is not a
	// valid condition reason. The CSI spec limits strings to 128 bytes.
	for _, healthStatus := range []*csi.VolumeHealth_VolumeHealthEntry{
		ioDisabledHealthStatus,
		ioPerformanceStalledHealthStatus,
		ioPerformanceSeverelyDegradedHealthStatus,
		ioPerformanceDegradedHealthStatus,
	} {
		assert.Empty(t, metav1validation.IsValidConditionReason(healthStatus.GetReason()), healthStatus.GetReason())
		assert.LessOrEqual(t, len(healthStatus.GetReason()), 128, healthStatus.GetReason())
		assert.LessOrEqual(t, len(healthStatus.GetMessage()), 128, healthStatus.GetMessage())
	}
}

func TestControllerGetVolumeHealth(t *testing.T) {
	testCases := []struct {
		name                 string
		volumeID             string
		volumeStatus         *types.VolumeStatusItem
		cloudErr             error
		expectCloudCall      bool
		expectedVolumeHealth *csi.VolumeHealth
		expectedCode         codes.Code
	}{
		{
			name:            "success: healthy volume",
			volumeID:        "vol-041d64aaa8be8ddb4",
			volumeStatus:    &gp3RecoveredVolumeStatus,
			expectCloudCall: true,
			expectedVolumeHealth: &csi.VolumeHealth{
				VolumeId: "vol-041d64aaa8be8ddb4",
			},
		},
		{
			name:            "success: unhealthy volume",
			volumeID:        "vol-041d64aaa8be8ddb4",
			volumeStatus:    &gp3PausedVolumeStatus,
			expectCloudCall: true,
			expectedVolumeHealth: &csi.VolumeHealth{
				VolumeId:       "vol-041d64aaa8be8ddb4",
				HealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceStalledHealthStatus},
			},
		},
		{
			name:     "success: node-local volume",
			volumeID: NodeLocalVolumeHandlePrefix + "dev/xvdf",
			expectedVolumeHealth: &csi.VolumeHealth{
				VolumeId: NodeLocalVolumeHandlePrefix + "dev/xvdf",
			},
		},
		{
			name:         "fail: no volume ID",
			expectedCode: codes.InvalidArgument,
		},
		{
			name:            "fail: volume not found",
			volumeID:        "vol-073d6bf3ff0db637b",
			cloudErr:        cloud.ErrNotFound,
			expectCloudCall: true,
			expectedCode:    codes.NotFound,
		},
		{
			name:            "fail: cloud error",
			volumeID:        "vol-041d64aaa8be8ddb4",
			cloudErr:        errors.New("RequestLimitExceeded"),
			expectCloudCall: true,
			expectedCode:    codes.Internal,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			awsDriver, _, mockCloud := createControllerService(t)
			if tc.expectCloudCall {
				mockCloud.EXPECT().GetVolumeStatus(gomock.Eq(t.Context()), gomock.Eq(tc.volumeID)).Return(tc.volumeStatus, tc.cloudErr)
			}

			resp, err := awsDriver.ControllerGetVolumeHealth(t.Context(), &csi.ControllerGetVolumeHealthRequest{VolumeId: tc.volumeID})
			if tc.expectedCode != codes.OK {
				checkExpectedErrorCode(t, err, tc.expectedCode)
				return
			}
			require.NoError(t, err)
			if diff := cmp.Diff(tc.expectedVolumeHealth, resp.GetVolumeHealth(), protocmp.Transform()); diff != "" {
				t.Fatalf("ControllerGetVolumeHealth() returned unexpected volume health (-want +got):\n%s", diff)
			}
		})
	}
}

func TestControllerListVolumeHealth(t *testing.T) {
	// DescribeVolumeStatus NextTokens are 364 bytes, more than the 128 bytes CSI allows for next_token.
	ec2NextToken := strings.Repeat("t", 364)

	t.Run("success: one page", func(t *testing.T) {
		awsDriver, _, mockCloud := createControllerService(t)
		mockCloud.EXPECT().ListVolumeStatuses(gomock.Eq(t.Context()), gomock.Eq(int32(0)), gomock.Eq("")).Return(&cloud.ListVolumeStatusesResponse{
			VolumeStatuses: []types.VolumeStatusItem{gp3PausedVolumeStatus, gp3RecoveredVolumeStatus, ioDisabledVolumeStatus},
		}, nil)

		resp, err := awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{})
		require.NoError(t, err)
		expected := &csi.ControllerListVolumeHealthResponse{
			Entries: []*csi.VolumeHealth{
				{
					VolumeId:       "vol-041d64aaa8be8ddb4",
					HealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioPerformanceStalledHealthStatus},
				},
				{
					VolumeId:       "vol-1234567890abcdef1",
					HealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{ioDisabledHealthStatus},
				},
			},
		}
		if diff := cmp.Diff(expected, resp, protocmp.Transform()); diff != "" {
			t.Fatalf("ControllerListVolumeHealth() returned unexpected response (-want +got):\n%s", diff)
		}
	})

	t.Run("success: pages", func(t *testing.T) {
		awsDriver, _, mockCloud := createControllerService(t)
		gomock.InOrder(
			mockCloud.EXPECT().ListVolumeStatuses(gomock.Eq(t.Context()), gomock.Eq(int32(5)), gomock.Eq("")).Return(&cloud.ListVolumeStatusesResponse{
				NextToken: ec2NextToken,
			}, nil),
			mockCloud.EXPECT().ListVolumeStatuses(gomock.Eq(t.Context()), gomock.Eq(int32(5)), gomock.Eq(ec2NextToken)).Return(&cloud.ListVolumeStatusesResponse{
				VolumeStatuses: []types.VolumeStatusItem{gp3PausedVolumeStatus},
			}, nil),
		)

		// EC2 filters after paginating, so a page can be empty and still have more pages after it.
		resp, err := awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{MaxEntries: 5})
		require.NoError(t, err)
		assert.Empty(t, resp.GetEntries())
		assert.NotEmpty(t, resp.GetNextToken())
		assert.LessOrEqual(t, len(resp.GetNextToken()), 128)

		resp, err = awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{MaxEntries: 5, StartingToken: resp.GetNextToken()})
		require.NoError(t, err)
		assert.Len(t, resp.GetEntries(), 1)
		assert.Empty(t, resp.GetNextToken())
	})

	t.Run("fail: unknown starting token", func(t *testing.T) {
		awsDriver, _, _ := createControllerService(t)
		_, err := awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{StartingToken: ec2NextToken})
		checkExpectedErrorCode(t, err, codes.Aborted)
	})

	t.Run("fail: negative max entries", func(t *testing.T) {
		awsDriver, _, _ := createControllerService(t)
		_, err := awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{MaxEntries: -1})
		checkExpectedErrorCode(t, err, codes.InvalidArgument)
	})

	errorTestCases := []struct {
		name         string
		maxEntries   int32
		cloudErr     error
		expectedCode codes.Code
	}{
		{
			name:         "fail: max entries below the EC2 minimum",
			maxEntries:   1,
			cloudErr:     cloud.ErrInvalidMaxResults,
			expectedCode: codes.InvalidArgument,
		},
		{
			name:         "fail: cloud error",
			cloudErr:     errors.New("RequestLimitExceeded"),
			expectedCode: codes.Internal,
		},
	}
	for _, tc := range errorTestCases {
		t.Run(tc.name, func(t *testing.T) {
			awsDriver, _, mockCloud := createControllerService(t)
			mockCloud.EXPECT().ListVolumeStatuses(gomock.Eq(t.Context()), gomock.Eq(tc.maxEntries), gomock.Eq("")).Return(nil, tc.cloudErr)

			_, err := awsDriver.ControllerListVolumeHealth(t.Context(), &csi.ControllerListVolumeHealthRequest{MaxEntries: tc.maxEntries})
			checkExpectedErrorCode(t, err, tc.expectedCode)
		})
	}
}

func checkExpectedErrorCode(t *testing.T, err error, expectedCode codes.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("Expected operation to fail but got no error")
	}

	srvErr, ok := status.FromError(err)
	if !ok {
		t.Fatalf("Could not get error status code from error: %v", srvErr)
	}
	if srvErr.Code() != expectedCode {
		t.Fatalf("Expected Aborted but got: %s", srvErr.Code())
	}
}

func createControllerService(t *testing.T) (ControllerService, *gomock.Controller, *cloud.MockCloud) {
	t.Helper()
	mockCtl := gomock.NewController(t)
	mockCloud := cloud.NewMockCloud(mockCtl)
	awsDriver := ControllerService{
		cloud:              mockCloud,
		inFlight:           internal.NewInFlight(),
		options:            &Options{},
		volumeHealthTokens: expiringcache.New[string, string](volumeHealthTokenExpiration),
	}
	return awsDriver, mockCtl, mockCloud
}

func TestCreateVolumeMultiAZ(t *testing.T) {
	configurationType := types.MultiAzConfigurationTypeMultiAz1
	stdVolCap := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}
	stdVolSize := int64(5 * 1024 * 1024 * 1024)
	stdCapRange := &csi.CapacityRange{RequiredBytes: stdVolSize}

	threeAZTopology := &csi.TopologyRequirement{
		Requisite: []*csi.Topology{
			{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
			{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
			{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1c"}},
		},
		Preferred: []*csi.Topology{
			{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
		},
	}

	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "success multi-az-1 with 3 AZ topology",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					AccessibilityRequirements: threeAZTopology,
				}

				ctx := t.Context()

				mockDisk := &cloud.Disk{
					VolumeID:         "vol-multi-az",
					AvailabilityZone: "us-east-1a",
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					StandbyZones:     []cloud.AvailabilityZone{{Name: "us-east-1b"}},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()

				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOptions := &cloud.DiskOptions{
					CapacityBytes:     stdVolSize,
					AvailabilityZone:  "us-east-1a",
					ConfigurationType: &configurationType,
					TopologyZones: []cloud.AvailabilityZone{
						{Name: "us-east-1a"},
						{Name: "us-east-1b"},
						{Name: "us-east-1c"},
					},
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				require.NoError(t, err)
				require.NotNil(t, resp)

				vol := resp.GetVolume()
				require.NotNil(t, vol)
				assert.Equal(t, "true", vol.GetVolumeContext()[IsMultiAZKey])
				assert.Len(t, vol.GetAccessibleTopology(), 2)
				assert.Equal(t, "us-east-1a", vol.GetAccessibleTopology()[0].GetSegments()[WellKnownZoneTopologyKey])
				assert.Equal(t, "us-east-1b", vol.GetAccessibleTopology()[1].GetSegments()[WellKnownZoneTopologyKey])
			},
		},
		{
			name: "success multi-az snapshot restore",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snapshot-id",
							},
						},
					},
					AccessibilityRequirements: threeAZTopology,
				}

				ctx := t.Context()
				mockDisk := &cloud.Disk{
					VolumeID:         "vol-multi-az",
					AvailabilityZone: "us-east-1a",
					CapacityGiB:      util.BytesToGiB(stdVolSize),
					SnapshotID:       "snapshot-id",
					StandbyZones:     []cloud.AvailabilityZone{{Name: "us-east-1b"}},
				}

				mockCtl := gomock.NewController(t)
				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOptions := &cloud.DiskOptions{
					CapacityBytes:     stdVolSize,
					AvailabilityZone:  "us-east-1a",
					ConfigurationType: &configurationType,
					SnapshotID:        "snapshot-id",
					TopologyZones: []cloud.AvailabilityZone{
						{Name: "us-east-1a"},
						{Name: "us-east-1b"},
						{Name: "us-east-1c"},
					},
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.Equal(t, "snapshot-id", resp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId())
				require.Len(t, resp.GetVolume().GetAccessibleTopology(), 2)
				assert.Equal(t, "us-east-1a", resp.GetVolume().GetAccessibleTopology()[0].GetSegments()[WellKnownZoneTopologyKey])
				assert.Equal(t, "us-east-1b", resp.GetVolume().GetAccessibleTopology()[1].GetSegments()[WellKnownZoneTopologyKey])
			},
		},
		{
			name: "failure multi-az clone",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "vol-source",
							},
						},
					},
					AccessibilityRequirements: threeAZTopology,
				}

				awsDriver := ControllerService{
					cloud:    cloud.NewMockCloud(gomock.NewController(t)),
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				require.Error(t, err)
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
			},
		},
		{
			name: "failure insufficient standby topology",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
						},
					},
				}

				mockCloud := cloud.NewMockCloud(gomock.NewController(t))
				mockCloud.EXPECT().CreateDisk(testutil.AnyContext(), req.GetName(), testutil.OfType(&cloud.DiskOptions{})).Return(nil, cloud.ErrNotEnoughStandbyZones)
				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				require.Error(t, err)
				assert.Equal(t, codes.ResourceExhausted, status.Code(err))
			},
		},
		{
			name: "failure latency lookup",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					AccessibilityRequirements: threeAZTopology,
				}

				mockCtl := gomock.NewController(t)
				mockCloud := cloud.NewMockCloud(mockCtl)
				mockCloud.EXPECT().CreateDisk(testutil.AnyContext(), req.GetName(), testutil.OfType(&cloud.DiskOptions{})).Return(nil, cloud.ErrStandbyZoneSelection)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				require.Error(t, err)
				assert.Equal(t, codes.Internal, status.Code(err))
			},
		},
		{
			name: "success multi-az-1 with AZ IDs",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{Segments: map[string]string{ZoneIDTopologyKey: "use1-az4"}},
							{Segments: map[string]string{ZoneIDTopologyKey: "use1-az6"}},
						},
						Preferred: []*csi.Topology{
							{Segments: map[string]string{ZoneIDTopologyKey: "use1-az4"}},
						},
					},
				}

				ctx := t.Context()
				mockDisk := &cloud.Disk{
					VolumeID:           "vol-multi-az",
					AvailabilityZone:   "us-east-1c",
					AvailabilityZoneID: "use1-az4",
					CapacityGiB:        util.BytesToGiB(stdVolSize),
					StandbyZones:       []cloud.AvailabilityZone{{Name: "us-east-1d"}},
				}

				mockCtl := gomock.NewController(t)
				defer mockCtl.Finish()
				mockCloud := cloud.NewMockCloud(mockCtl)
				expectedOptions := &cloud.DiskOptions{
					CapacityBytes:      stdVolSize,
					AvailabilityZoneID: "use1-az4",
					ConfigurationType:  &configurationType,
					TopologyZones: []cloud.AvailabilityZone{
						{ID: "use1-az4"},
						{ID: "use1-az6"},
					},
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(gomock.Eq(ctx), gomock.Eq(req.GetName()), gomock.Eq(expectedOptions)).Return(mockDisk, nil)

				awsDriver := ControllerService{
					cloud:    mockCloud,
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				resp, err := awsDriver.CreateVolume(ctx, req)
				require.NoError(t, err)
				require.NotNil(t, resp)
				require.Len(t, resp.GetVolume().GetAccessibleTopology(), 2)
				assert.Equal(t, "us-east-1c", resp.GetVolume().GetAccessibleTopology()[0].GetSegments()[WellKnownZoneTopologyKey])
				assert.Equal(t, "us-east-1d", resp.GetVolume().GetAccessibleTopology()[1].GetSegments()[WellKnownZoneTopologyKey])
			},
		},
		{
			name: "failure invalid configuration type",
			testFunc: func(t *testing.T) {
				t.Helper()
				req := &csi.CreateVolumeRequest{
					Name:               "multi-az-vol",
					CapacityRange:      stdCapRange,
					VolumeCapabilities: stdVolCap,
					Parameters: map[string]string{
						ConfigurationTypeKey: "invalid",
					},
				}

				awsDriver := ControllerService{
					cloud:    cloud.NewMockCloud(gomock.NewController(t)),
					inFlight: internal.NewInFlight(),
					options:  &Options{},
				}

				_, err := awsDriver.CreateVolume(t.Context(), req)
				require.EqualError(t, err, "rpc error: code = InvalidArgument desc = The only supported configurationType is multi-az-1")
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestCreateVolumeMultiAZTopology(t *testing.T) {
	const capacityGiB = 5
	configurationType := types.MultiAzConfigurationTypeMultiAz1
	testCases := []struct {
		name        string
		requirement *csi.TopologyRequirement
		primary     volumeTopology
		zones       []cloud.AvailabilityZone
		errCode     codes.Code
	}{
		{
			name: "preserve preferred order and remove duplicate candidates",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1c"}},
				},
			},
			primary: volumeTopology{zone: "us-east-1b"},
			zones: []cloud.AvailabilityZone{
				{Name: "us-east-1b"},
				{Name: "us-east-1a"},
				{Name: "us-east-1c"},
			},
		},
		{
			name: "do not combine AZ and AZ ID from different topologies",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: "use1-az4"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
				},
				Requisite: []*csi.Topology{
					{Segments: map[string]string{ZoneIDTopologyKey: "use1-az4"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
				},
			},
			primary: volumeTopology{zoneID: "use1-az4"},
			zones: []cloud.AvailabilityZone{
				{ID: "use1-az4"},
				{Name: "us-east-1b"},
			},
		},
		{
			name: "keep AZ and AZ ID from the same topology",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "us-east-1a",
						ZoneIDTopologyKey:        "use1-az4",
					}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
				},
			},
			primary: volumeTopology{zone: "us-east-1a", zoneID: "use1-az4"},
			zones: []cloud.AvailabilityZone{
				{Name: "us-east-1a", ID: "use1-az4"},
				{Name: "us-east-1b"},
			},
		},
		{
			name: "do not use an outpost from a different topology",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "us-east-1b",
						AwsPartitionKey:          "aws",
						AwsRegionKey:             "us-east-1",
						AwsAccountIDKey:          "123456789012",
						AwsOutpostIDKey:          "op-12345678901234567",
					}},
				},
			},
			primary: volumeTopology{zone: "us-east-1a"},
			zones: []cloud.AvailabilityZone{
				{Name: "us-east-1a"},
				{Name: "us-east-1b"},
			},
		},
		{
			name: "use the well-known key for primary and standby candidates",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "us-east-1a",
						ZoneTopologyKey:          "us-east-1c",
					}},
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "us-east-1b",
						ZoneTopologyKey:          "us-east-1c",
					}},
				},
			},
			primary: volumeTopology{zone: "us-east-1a"},
			zones: []cloud.AvailabilityZone{
				{Name: "us-east-1a"},
				{Name: "us-east-1b"},
			},
		},
		{
			name: "ignore invalid topologies for primary and standby candidates",
			requirement: &csi.TopologyRequirement{
				Preferred: []*csi.Topology{
					nil,
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "",
						ZoneTopologyKey:          "us-east-1c",
					}},
				},
				Requisite: []*csi.Topology{
					nil,
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "",
						ZoneTopologyKey:          "us-east-1c",
					}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1a"}},
					{Segments: map[string]string{WellKnownZoneTopologyKey: "us-east-1b"}},
				},
			},
			primary: volumeTopology{zone: "us-east-1a"},
			zones: []cloud.AvailabilityZone{
				{Name: "us-east-1a"},
				{Name: "us-east-1b"},
			},
		},
		{
			name: "reject requisite topologies without a usable AZ",
			requirement: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{Segments: map[string]string{
						WellKnownZoneTopologyKey: "",
						ZoneTopologyKey:          "us-east-1a",
					}},
				},
			},
			errCode: codes.ResourceExhausted,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.CreateVolumeRequest{
				Name: "multi-az-topology",
				VolumeCapabilities: []*csi.VolumeCapability{{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
				}},
				CapacityRange:             &csi.CapacityRange{RequiredBytes: util.GiBToBytes(capacityGiB)},
				Parameters:                map[string]string{ConfigurationTypeKey: string(configurationType)},
				AccessibilityRequirements: tc.requirement,
			}
			mockCloud := cloud.NewMockCloud(gomock.NewController(t))
			if tc.errCode == codes.OK {
				opts := &cloud.DiskOptions{
					CapacityBytes:      util.GiBToBytes(capacityGiB),
					AvailabilityZone:   tc.primary.zone,
					AvailabilityZoneID: tc.primary.zoneID,
					OutpostArn:         tc.primary.outpostArn,
					ConfigurationType:  &configurationType,
					TopologyZones:      tc.zones,
					Tags: map[string]string{
						cloud.VolumeNameTagKey:   req.GetName(),
						cloud.AwsEbsDriverTagKey: "true",
					},
				}
				mockCloud.EXPECT().CreateDisk(testutil.AnyContext(), req.GetName(), gomock.Eq(opts)).Return(&cloud.Disk{
					VolumeID:         "vol-multi-az",
					CapacityGiB:      capacityGiB,
					AvailabilityZone: "us-east-1a",
					StandbyZones:     []cloud.AvailabilityZone{{Name: "us-east-1b"}},
				}, nil)
			}
			controller := ControllerService{
				cloud:    mockCloud,
				inFlight: internal.NewInFlight(),
				options:  &Options{},
			}
			response, err := controller.CreateVolume(t.Context(), req)
			if tc.errCode != codes.OK {
				require.Error(t, err)
				assert.Equal(t, tc.errCode, status.Code(err))
				return
			}
			require.NoError(t, err)
			require.Len(t, response.GetVolume().GetAccessibleTopology(), 2)
			assert.Equal(t, "true", response.GetVolume().GetVolumeContext()[IsMultiAZKey])
		})
	}
}
