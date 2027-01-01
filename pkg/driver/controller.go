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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/volume-modifier-for-k8s/pkg/rpc"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/cloud"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/coalescer"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/driver/internal"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/expiringcache"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/plugin"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/util"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/util/template"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/klog/v2"
)

// Supported access modes.
const (
	SingleNodeWriter     = csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	MultiNodeMultiWriter = csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
)

var (
	// controllerCaps represents the capability of controller service.
	controllerCaps = []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_VOLUME_HEALTH,
		csi.ControllerServiceCapability_RPC_LIST_VOLUME_HEALTH,
	}
)

const trueStr = "true"
const isManagedByDriver = trueStr

// volumeHealthTokenExpiration is how long a next_token returned by ControllerListVolumeHealth stays valid.
const volumeHealthTokenExpiration = 10 * time.Minute

// ControllerService represents the controller service of CSI driver.
type ControllerService struct {
	cloud                 cloud.Cloud
	inFlight              *internal.InFlight
	options               *Options
	modifyVolumeCoalescer coalescer.Coalescer[modifyVolumeRequest, int32]
	// volumeHealthTokens maps the next_token values returned by ControllerListVolumeHealth to EC2 NextTokens,
	// which are longer than the 128 bytes the CSI spec allows for a string field.
	volumeHealthTokens expiringcache.ExpiringCache[string, string]
	rpc.UnimplementedModifyServer
	csi.UnimplementedControllerServer
}

// NewControllerService creates a new controller service.
func NewControllerService(c cloud.Cloud, o *Options) *ControllerService {
	return &ControllerService{
		cloud:                 c,
		options:               o,
		inFlight:              internal.NewInFlight(),
		modifyVolumeCoalescer: newModifyVolumeCoalescer(c, o),
		volumeHealthTokens:    expiringcache.New[string, string](volumeHealthTokenExpiration),
	}
}

func (d *ControllerService) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	klog.V(4).InfoS("CreateVolume: called", "args", util.SanitizeRequest(req))
	if err := validateCreateVolumeRequest(req); err != nil {
		return nil, err
	}
	volSizeBytes, err := getVolSizeBytes(req)
	if err != nil {
		return nil, err
	}
	volName := req.GetName()
	volCap := req.GetVolumeCapabilities()

	multiAttach := false
	for _, c := range volCap {
		if c.GetAccessMode().GetMode() == MultiNodeMultiWriter && isBlock(c) {
			klog.V(4).InfoS("CreateVolume: multi-attach is enabled", "volumeID", volName)
			multiAttach = true
		}
	}

	// check if a request is already in-flight
	if ok := d.inFlight.Insert(volName); !ok {
		msg := fmt.Sprintf("Create volume request for %s is already in progress", volName)
		return nil, status.Error(codes.Aborted, msg)
	}
	defer d.inFlight.Delete(volName)

	var (
		volumeType               string
		iopsPerGB                int32
		allowIOPSPerGBIncrease   bool
		iops                     int32
		throughput               int32
		volumeInitializationRate int32
		trimOnAttach             string
		isEncrypted              *bool
		kmsKeyID                 string
		tagsToEvaluate           = make([]string, 0)
		volumeTags               = map[string]string{
			cloud.VolumeNameTagKey:   volName,
			cloud.AwsEbsDriverTagKey: isManagedByDriver,
		}
		blockSize                   string
		inodeSize                   string
		bytesPerInode               string
		numberOfInodes              string
		ext4BigAlloc                bool
		ext4ClusterSize             string
		ext4EncryptionSupport       bool
		blockAttachUntilInitialized bool
		configurationType           *types.MultiAzConfigurationType
	)

	tProps := new(template.PVProps)

	for key, value := range req.GetParameters() {
		if err := validateBooleanParameter(key, value); err != nil {
			return nil, err
		}
		switch strings.ToLower(key) {
		case "fstype":
			klog.InfoS("\"fstype\" is deprecated, please use \"csi.storage.k8s.io/fstype\" instead")
		case VolumeTypeKey:
			volumeType = value
		case IopsPerGBKey:
			parseIopsPerGBKey, parseIopsPerGBKeyErr := strconv.ParseInt(value, 10, 32)
			if parseIopsPerGBKeyErr != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse invalid iopsPerGB: %v", parseIopsPerGBKeyErr)
			}
			iopsPerGB = int32(parseIopsPerGBKey)
			volumeTags[cloud.IOPSPerGBKey] = strconv.Itoa(int(iopsPerGB))
		case AllowAutoIOPSIncreaseOnModifyKey:
			volumeTags[cloud.AllowAutoIOPSIncreaseOnModifyKey] = strconv.FormatBool(isTrue(value))
		case AllowAutoIOPSPerGBIncreaseKey:
			allowIOPSPerGBIncrease = isTrue(value)
		case IopsKey:
			parseIopsKey, parseIopsKeyErr := strconv.ParseInt(value, 10, 32)
			if parseIopsKeyErr != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse invalid iops: %v", parseIopsKeyErr)
			}
			iops = int32(parseIopsKey)
		case VolumeInitializationRateKey:
			parseInitRate, parseInitRateErr := strconv.ParseInt(value, 10, 32)
			if parseInitRateErr != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse invalid volumeInitializationRate: %v", parseInitRateErr)
			}
			volumeInitializationRate = int32(parseInitRate)
		case ThroughputKey:
			parseThroughput, parseThroughputErr := strconv.ParseInt(value, 10, 32)
			if parseThroughputErr != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse invalid throughput: %v", parseThroughputErr)
			}
			throughput = int32(parseThroughput)
		case EncryptedKey:
			isEncrypted = aws.Bool(isTrue(value))
		case KmsKeyIDKey:
			kmsKeyID = value
		case PVCNameKey:
			volumeTags[PVCNameTag] = value
			tProps.PVCName = value
		case PVCNamespaceKey:
			volumeTags[PVCNamespaceTag] = value
			tProps.PVCNamespace = value
		case PVNameKey:
			volumeTags[PVNameTag] = value
			tProps.PVName = value
		case DeprecatedBlockExpressKey:
			klog.V(2).InfoS("blockExpress key is deprecated and has no effect, all io2 volumes are now Block Express and share the same IOPS cap")
		case BlockSizeKey:
			if isAlphanumeric := util.StringIsAlphanumeric(value); !isAlphanumeric {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse blockSize (%s): %v", value, err)
			}
			blockSize = value
		case InodeSizeKey:
			if isAlphanumeric := util.StringIsAlphanumeric(value); !isAlphanumeric {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse inodeSize (%s): %v", value, err)
			}
			inodeSize = value
		case BytesPerInodeKey:
			if isAlphanumeric := util.StringIsAlphanumeric(value); !isAlphanumeric {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse bytesPerInode (%s): %v", value, err)
			}
			bytesPerInode = value
		case NumberOfInodesKey:
			if isAlphanumeric := util.StringIsAlphanumeric(value); !isAlphanumeric {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse numberOfInodes (%s): %v", value, err)
			}
			numberOfInodes = value
		case Ext4BigAllocKey:
			ext4BigAlloc = isTrue(value)
		case Ext4ClusterSizeKey:
			if isAlphanumeric := util.StringIsAlphanumeric(value); !isAlphanumeric {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse ext4ClusterSize (%s): %v", value, err)
			}
			ext4ClusterSize = value
		case Ext4EncryptionSupportKey:
			ext4EncryptionSupport = isTrue(value)
		case BlockAttachUntilInitializedKey:
			blockAttachUntilInitialized = isTrue(value)
		case TrimOnAttachKey:
			trimOnAttach = value
		case ConfigurationTypeKey:
			parsedConfigurationType := types.MultiAzConfigurationType(value)
			if parsedConfigurationType != types.MultiAzConfigurationTypeMultiAz1 {
				return nil, status.Errorf(codes.InvalidArgument, "The only supported configurationType is %s", types.MultiAzConfigurationTypeMultiAz1)
			}
			configurationType = &parsedConfigurationType
		default:
			if strings.HasPrefix(key, TagKeyPrefix) {
				tagsToEvaluate = append(tagsToEvaluate, value)
			} else {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid parameter key %s for CreateVolume", key)
			}
		}
	}

	mutableParameters := req.GetMutableParameters()

	// "Values specified in mutable_parameters MUST take precedence over the values from parameters."
	// https://github.com/container-storage-interface/spec/blob/master/spec.md#createvolume
	for key, value := range mutableParameters {
		switch key {
		case IopsKey:
			vacIops, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse IOPS: %q", value)
			}
			iops = int32(vacIops)
		case ThroughputKey:
			vacThroughput, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse throughput: %q", value)
			}
			throughput = int32(vacThroughput)
		case DeprecatedModificationKeyVolumeType:
			if _, ok := mutableParameters[ModificationKeyVolumeType]; ok {
				klog.Infof("Ignoring deprecated key `volumeType` because preferred key `type` is present")
				continue
			}
			klog.InfoS("Key `volumeType` is deprecated, please use `type` instead")
			volumeType = value
		case VolumeTypeKey:
			volumeType = value
		case ModificationKeyTrimOnAttach:
			trimOnAttach = value
		default:
			switch {
			case strings.HasPrefix(key, ModificationAddTag):
				tagsToEvaluate = append(tagsToEvaluate, value)
			default:
				return nil, status.Errorf(codes.InvalidArgument, "Invalid mutable parameter key: %s", key)
			}
		}
	}

	for key, value := range d.options.ExtraTags {
		tagsToEvaluate = append(tagsToEvaluate, key+"="+value)
	}

	addTags, err := template.Evaluate(tagsToEvaluate, tProps, d.options.WarnOnInvalidTag)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Error interpolating tag value: %v", err)
	}

	if err = validateExtraTags(addTags, d.options.WarnOnInvalidTag); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid tag value: %v", err)
	}

	// fill volume tags - set cluster tags first so user tags can override them
	if d.options.KubernetesClusterID != "" {
		resourceLifecycleTag := ResourceLifecycleTagPrefix + d.options.KubernetesClusterID
		volumeTags[resourceLifecycleTag] = ResourceLifecycleOwned
		volumeTags[NameTag] = d.options.KubernetesClusterID + "-dynamic-" + volName
		volumeTags[KubernetesClusterTag] = d.options.KubernetesClusterID
		volumeTags[ClusterNameTagKey] = d.options.KubernetesClusterID
	}

	maps.Copy(volumeTags, addTags)

	responseCtx := map[string]string{}

	if len(blockSize) > 0 {
		responseCtx[BlockSizeKey] = blockSize
		if err = validateFormattingOption(volCap, BlockSizeKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if len(inodeSize) > 0 {
		responseCtx[InodeSizeKey] = inodeSize
		if err = validateFormattingOption(volCap, InodeSizeKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if len(bytesPerInode) > 0 {
		responseCtx[BytesPerInodeKey] = bytesPerInode
		if err = validateFormattingOption(volCap, BytesPerInodeKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if len(numberOfInodes) > 0 {
		responseCtx[NumberOfInodesKey] = numberOfInodes
		if err = validateFormattingOption(volCap, NumberOfInodesKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if ext4BigAlloc {
		responseCtx[Ext4BigAllocKey] = trueStr
		if err = validateFormattingOption(volCap, Ext4BigAllocKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if len(ext4ClusterSize) > 0 {
		responseCtx[Ext4ClusterSizeKey] = ext4ClusterSize
		if err = validateFormattingOption(volCap, Ext4ClusterSizeKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if ext4EncryptionSupport {
		responseCtx[Ext4EncryptionSupportKey] = trueStr
		if err = validateFormattingOption(volCap, Ext4EncryptionSupportKey, FileSystemConfigs); err != nil {
			return nil, err
		}
	}
	if blockAttachUntilInitialized {
		responseCtx[BlockAttachUntilInitializedKey] = trueStr
	}

	if !ext4BigAlloc && len(ext4ClusterSize) > 0 {
		return nil, status.Errorf(codes.InvalidArgument, "Cannot set ext4BigAllocClusterSize when ext4BigAlloc is false")
	}

	snapshotID := ""
	volumeID := ""
	volumeSource := req.GetVolumeContentSource()
	if volumeSource != nil {
		sourceSnapshot := volumeSource.GetSnapshot()
		sourceVolume := volumeSource.GetVolume()

		if sourceSnapshot != nil && sourceVolume != nil {
			return nil, status.Error(codes.InvalidArgument, "Cannot have more than one volume source")
		}

		if sourceSnapshot == nil && sourceVolume == nil {
			return nil, status.Error(codes.InvalidArgument, "Unsupported volumeContentSource type")
		}

		if sourceSnapshot != nil {
			snapshotID = sourceSnapshot.GetSnapshotId()
		}

		if sourceVolume != nil {
			volumeID = sourceVolume.GetVolumeId()
			if trimOnAttach != "" {
				return nil, status.Error(codes.InvalidArgument, "trimOnAttach is not supported when cloning a volume")
			}
		}
	}
	var sourceTopology *volumeTopology
	// create or clone a new volume
	if volumeID != "" {
		if configurationType != nil {
			// CopyVolumes does not support ConfigurationType, so reject the request here.
			return nil, status.Error(codes.InvalidArgument, "Multi-AZ volumes are not supported for clones")
		}
		sourceVolume, err := d.cloud.GetDiskByID(ctx, volumeID)

		if err != nil {
			return nil, status.Errorf(codes.NotFound, "Error source volume with volumeID %v not found: %v", volumeID, err)
		}

		sourceTopology = &volumeTopology{
			zone:       sourceVolume.AvailabilityZone,
			zoneID:     sourceVolume.AvailabilityZoneID,
			outpostArn: sourceVolume.OutpostArn,
		}
	}
	topology, err := pickVolumeTopology(req.GetAccessibilityRequirements(), sourceTopology)
	if err != nil {
		return nil, err
	}

	var topologyZones []cloud.AvailabilityZone
	if configurationType != nil && *configurationType == types.MultiAzConfigurationTypeMultiAz1 {
		topologyZones = availabilityZonesFromTopologyRequirement(req.GetAccessibilityRequirements())
	}

	opts := &cloud.DiskOptions{
		CapacityBytes:            volSizeBytes,
		Tags:                     volumeTags,
		VolumeType:               volumeType,
		IOPSPerGB:                iopsPerGB,
		AllowIOPSPerGBIncrease:   allowIOPSPerGBIncrease,
		IOPS:                     iops,
		Throughput:               throughput,
		AvailabilityZone:         topology.zone,
		AvailabilityZoneID:       topology.zoneID,
		OutpostArn:               topology.outpostArn,
		Encrypted:                isEncrypted,
		KmsKeyID:                 kmsKeyID,
		SnapshotID:               snapshotID,
		SourceVolumeID:           volumeID,
		MultiAttachEnabled:       multiAttach,
		VolumeInitializationRate: volumeInitializationRate,
		TrimOnAttach:             trimOnAttach,
		ConfigurationType:        configurationType,
		TopologyZones:            topologyZones,
	}

	disk, err := d.cloud.CreateDisk(ctx, volName, opts)
	if err != nil {
		var errCode codes.Code
		switch {
		case errors.Is(err, cloud.ErrIdempotentParameterMismatch), errors.Is(err, cloud.ErrAlreadyExists):
			errCode = codes.AlreadyExists
		case errors.Is(err, cloud.ErrInvalidArgument):
			errCode = codes.InvalidArgument
		case errors.Is(err, cloud.ErrSourceNotFound):
			errCode = codes.NotFound
		case errors.Is(err, cloud.ErrNotEnoughStandbyZones):
			errCode = codes.ResourceExhausted
		case errors.Is(err, cloud.ErrStandbyZoneSelection):
			errCode = codes.Internal
		default:
			errCode = codes.Aborted
		}
		return nil, status.Errorf(errCode, "Could not create volume %q: %v", volName, err)
	}
	responseCtx[IsMultiAZKey] = strconv.FormatBool(configurationType != nil && *configurationType == types.MultiAzConfigurationTypeMultiAz1)
	return newCreateVolumeResponse(disk, responseCtx), nil
}

func validateCreateVolumeRequest(req *csi.CreateVolumeRequest) error {
	volName := req.GetName()
	if len(volName) == 0 {
		return status.Error(codes.InvalidArgument, "Volume name not provided")
	}

	volCaps := req.GetVolumeCapabilities()
	if len(volCaps) == 0 {
		return status.Error(codes.InvalidArgument, "Volume capabilities not provided")
	}

	if !isValidVolumeCapabilities(volCaps) {
		return status.Error(codes.InvalidArgument, "Volume capabilities not supported")
	}
	return nil
}

func (d *ControllerService) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	klog.V(4).InfoS("DeleteVolume: called", "args", util.SanitizeRequest(req))
	if err := validateDeleteVolumeRequest(req); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	// check if a request is already in-flight
	if ok := d.inFlight.Insert(volumeID); !ok {
		msg := fmt.Sprintf(internal.VolumeOperationAlreadyExistsErrorMsg, volumeID)
		return nil, status.Error(codes.Aborted, msg)
	}
	defer d.inFlight.Delete(volumeID)

	if _, err := d.cloud.DeleteDisk(ctx, volumeID); err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			klog.V(4).InfoS("DeleteVolume: volume not found, returning with success")
			return &csi.DeleteVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "Could not delete volume ID %q: %v", volumeID, err)
	}

	return &csi.DeleteVolumeResponse{}, nil
}

func validateDeleteVolumeRequest(req *csi.DeleteVolumeRequest) error {
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	return nil
}

func (d *ControllerService) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	klog.V(4).InfoS("ControllerPublishVolume: called", "args", util.SanitizeRequest(req))

	volumeID := req.GetVolumeId()
	nodeID := req.GetNodeId()

	if isNodeLocalVolume(volumeID) {
		if !d.options.EnableNodeLocalVolumes {
			return nil, status.Error(codes.InvalidArgument, "node-local volumes are not enabled")
		}
		return d.controllerPublishVolumeNodeLocal(ctx, req)
	}

	if err := validateControllerPublishVolumeRequest(req); err != nil {
		return nil, err
	}

	if !d.inFlight.Insert(volumeID + nodeID) {
		return nil, status.Error(codes.Aborted, fmt.Sprintf(internal.VolumeOperationAlreadyExistsErrorMsg, volumeID))
	}
	defer d.inFlight.Delete(volumeID + nodeID)

	klog.V(2).InfoS("ControllerPublishVolume: attaching", "volumeID", volumeID, "nodeID", nodeID)
	knownSingleAZ := req.GetVolumeContext()[IsMultiAZKey] == strconv.FormatBool(false)
	devicePath, err := d.cloud.AttachDisk(ctx, volumeID, nodeID, knownSingleAZ)
	if err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "Volume %q not found", volumeID)
		}
		if errors.Is(err, cloud.ErrInvalidArgument) {
			return nil, status.Errorf(codes.InvalidArgument, "Cannot attach volume %q to node %q: %v", volumeID, nodeID, err)
		}
		if errors.Is(err, cloud.ErrLimitExceeded) {
			return nil, status.Errorf(codes.ResourceExhausted, "Attachment limit exceeded for volume %q on node %q: %v", volumeID, nodeID, err)
		}
		return nil, status.Errorf(codes.Internal, "Could not attach volume %q to node %q: %v", volumeID, nodeID, err)
	}
	klog.InfoS("ControllerPublishVolume: attached", "volumeID", volumeID, "nodeID", nodeID, "devicePath", devicePath)

	if val, ok := req.GetVolumeContext()[BlockAttachUntilInitializedKey]; ok && val == trueStr {
		isInitialized := false
		var err error

		klog.V(4).InfoS("Ensuring volume is initialized because volume context "+BlockAttachUntilInitializedKey+"=true", "volumeID", volumeID)

		for !isInitialized {
			isInitialized, err = d.cloud.IsVolumeInitialized(ctx, volumeID)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Cannot validate that volume %q is initialized while polling EC2 DescribeVolumeStatus: %v", volumeID, err)
			}
		}
	}

	pvInfo := map[string]string{DevicePathKey: devicePath}
	return &csi.ControllerPublishVolumeResponse{PublishContext: pvInfo}, nil
}

func validateControllerPublishVolumeRequest(req *csi.ControllerPublishVolumeRequest) error {
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	if len(req.GetNodeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Node ID not provided")
	}

	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	if !isValidCapability(volCap) {
		return status.Error(codes.InvalidArgument, "Volume capability not supported")
	}
	return nil
}

func (d *ControllerService) controllerPublishVolumeNodeLocal(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	nodeID := req.GetNodeId()

	deviceName := strings.TrimPrefix(volumeID, NodeLocalVolumeHandlePrefix)
	if deviceName == "" || deviceName == volumeID {
		return nil, status.Error(codes.InvalidArgument, "invalid node-local volume handle format")
	}
	deviceName = "/" + deviceName
	realVolumeID, err := d.cloud.GetVolumeIDByNodeAndDevice(ctx, nodeID, deviceName)
	if err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "Failed to find volume at device %s on node %s: %v", deviceName, nodeID, err)
		}
		return nil, status.Errorf(codes.Internal, "Failed to get volume at device %s on node %s: %v", deviceName, nodeID, err)
	}

	klog.InfoS("ControllerPublishVolume: resolved node-local volume", "volumeID", volumeID, "realVolumeID", realVolumeID, "nodeID", nodeID, "deviceName", deviceName)

	pvInfo := map[string]string{
		DevicePathKey: deviceName,
		VolumeIDKey:   realVolumeID,
	}
	return &csi.ControllerPublishVolumeResponse{PublishContext: pvInfo}, nil
}

func (d *ControllerService) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	klog.V(4).InfoS("ControllerUnpublishVolume: called", "args", util.SanitizeRequest(req))

	if err := validateControllerUnpublishVolumeRequest(req); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	nodeID := req.GetNodeId()

	if isNodeLocalVolume(volumeID) {
		klog.V(2).InfoS("ControllerUnpublishVolume: node-local mode, skipping detach", "volumeID", volumeID, "nodeID", nodeID)
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	if !d.inFlight.Insert(volumeID + nodeID) {
		return nil, status.Error(codes.Aborted, fmt.Sprintf(internal.VolumeOperationAlreadyExistsErrorMsg, volumeID))
	}
	defer d.inFlight.Delete(volumeID + nodeID)

	klog.V(2).InfoS("ControllerUnpublishVolume: detaching", "volumeID", volumeID, "nodeID", nodeID)
	if err := d.cloud.DetachDisk(ctx, volumeID, nodeID); err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			klog.InfoS("ControllerUnpublishVolume: attachment not found", "volumeID", volumeID, "nodeID", nodeID)
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "Could not detach volume %q from node %q: %v", volumeID, nodeID, err)
	}
	klog.InfoS("ControllerUnpublishVolume: detached", "volumeID", volumeID, "nodeID", nodeID)

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func validateControllerUnpublishVolumeRequest(req *csi.ControllerUnpublishVolumeRequest) error {
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	if len(req.GetNodeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Node ID not provided")
	}

	return nil
}

func (d *ControllerService) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	klog.V(4).InfoS("ControllerGetCapabilities: called", "args", req)

	caps := make([]*csi.ControllerServiceCapability, 0, len(controllerCaps))
	for _, capability := range controllerCaps {
		c := &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: capability,
				},
			},
		}
		caps = append(caps, c)
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

func (d *ControllerService) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	klog.V(4).InfoS("GetCapacity: called", "args", req)
	return nil, status.Error(codes.Unimplemented, "")
}

func (d *ControllerService) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	klog.V(4).InfoS("ListVolumes: called", "args", req)
	return nil, status.Error(codes.Unimplemented, "")
}

func (d *ControllerService) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	klog.V(4).InfoS("ValidateVolumeCapabilities: called", "args", req)
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	volCaps := req.GetVolumeCapabilities()
	if len(volCaps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities not provided")
	}

	// Node-local volumes don't need GetDiskByID validation
	if !isNodeLocalVolume(volumeID) {
		if _, err := d.cloud.GetDiskByID(ctx, volumeID); err != nil {
			if errors.Is(err, cloud.ErrNotFound) {
				return nil, status.Error(codes.NotFound, "Volume not found")
			}
			return nil, status.Errorf(codes.Internal, "Could not get volume with ID %q: %v", volumeID, err)
		}
	}

	var confirmed *csi.ValidateVolumeCapabilitiesResponse_Confirmed
	if isNodeLocalVolume(volumeID) {
		// For node-local volumes, allow RWX
		valid := true
		for _, c := range volCaps {
			if !isValidCapabilityForNodeLocal(c) {
				valid = false
				break
			}
		}
		if valid {
			confirmed = &csi.ValidateVolumeCapabilitiesResponse_Confirmed{VolumeCapabilities: volCaps}
		}
	} else if isValidVolumeCapabilities(volCaps) {
		confirmed = &csi.ValidateVolumeCapabilitiesResponse_Confirmed{VolumeCapabilities: volCaps}
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: confirmed,
	}, nil
}

func (d *ControllerService) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	klog.V(4).InfoS("ControllerExpandVolume: called", "args", util.SanitizeRequest(req))
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	if isNodeLocalVolume(volumeID) {
		return nil, status.Error(codes.InvalidArgument, "node-local volumes cannot be expanded")
	}

	capRange := req.GetCapacityRange()
	if capRange == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity range not provided")
	}

	newSize := util.RoundUpBytes(capRange.GetRequiredBytes())
	maxVolSize := capRange.GetLimitBytes()
	if maxVolSize > 0 && maxVolSize < newSize {
		return nil, status.Error(codes.InvalidArgument, "After round-up, volume size exceeds the limit specified")
	}

	actualSizeGiB, err := d.modifyVolumeCoalescer.Coalesce(volumeID, modifyVolumeRequest{
		newSize: newSize,
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not resize volume %q: %v", volumeID, err)
	}

	nodeExpansionRequired := true
	// if this is a raw block device, no expansion should be necessary on the node
	capability := req.GetVolumeCapability()
	if capability != nil && capability.GetBlock() != nil {
		nodeExpansionRequired = false
	}

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         util.GiBToBytes(actualSizeGiB),
		NodeExpansionRequired: nodeExpansionRequired,
	}, nil
}

func (d *ControllerService) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	klog.V(4).InfoS("ControllerModifyVolume: called", "args", util.SanitizeRequest(req))

	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	if isNodeLocalVolume(volumeID) {
		return nil, status.Error(codes.InvalidArgument, "node-local volumes cannot be modified")
	}

	options, err := parseModifyVolumeParameters(req.GetMutableParameters())
	if err != nil {
		return nil, err
	}

	_, err = d.modifyVolumeCoalescer.Coalesce(volumeID, modifyVolumeRequest{
		modifyDiskOptions: options.modifyDiskOptions,
		modifyTagsOptions: options.modifyTagsOptions,
	})
	if err != nil {
		return nil, err
	}

	return &csi.ControllerModifyVolumeResponse{}, nil
}

func (d *ControllerService) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	klog.V(4).InfoS("ControllerGetVolume: called", "args", req)
	return nil, status.Error(codes.Unimplemented, "")
}

func (d *ControllerService) ControllerGetVolumeHealth(ctx context.Context, req *csi.ControllerGetVolumeHealthRequest) (*csi.ControllerGetVolumeHealthResponse, error) {
	klog.V(4).InfoS("ControllerGetVolumeHealth: called", "args", util.SanitizeRequest(req))

	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	volumeHealth := &csi.VolumeHealth{VolumeId: volumeID}

	// A node-local volume is a different EBS volume on each node, so there is no single volume to check.
	if isNodeLocalVolume(volumeID) {
		return &csi.ControllerGetVolumeHealthResponse{VolumeHealth: volumeHealth}, nil
	}

	volumeStatus, err := d.cloud.GetVolumeStatus(ctx, volumeID)
	if err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "Volume %q not found", volumeID)
		}
		return nil, status.Errorf(codes.Internal, "Could not get health of volume %q: %v", volumeID, err)
	}

	volumeHealth.HealthStatuses = volumeHealthStatuses(volumeStatus)
	return &csi.ControllerGetVolumeHealthResponse{VolumeHealth: volumeHealth}, nil
}

func (d *ControllerService) ControllerListVolumeHealth(ctx context.Context, req *csi.ControllerListVolumeHealthRequest) (*csi.ControllerListVolumeHealthResponse, error) {
	klog.V(4).InfoS("ControllerListVolumeHealth: called", "args", util.SanitizeRequest(req))

	maxEntries := req.GetMaxEntries()
	if maxEntries < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "MaxEntries %d must not be negative", maxEntries)
	}

	var ec2NextToken string
	startingToken := req.GetStartingToken()
	if len(startingToken) != 0 {
		token, ok := d.volumeHealthTokens.Get(startingToken)
		if !ok {
			return nil, status.Errorf(codes.Aborted, "Invalid starting token %q", startingToken)
		}
		ec2NextToken = *token
	}

	page, err := d.cloud.ListVolumeStatuses(ctx, maxEntries, ec2NextToken)
	if err != nil {
		if errors.Is(err, cloud.ErrInvalidMaxResults) {
			return nil, status.Errorf(codes.InvalidArgument, "Error mapping MaxEntries to AWS MaxResults: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "Could not list volume health: %v", err)
	}

	// The CSI spec says the Plugin SHOULD omit volumes with no known adverse health condition.
	var entries []*csi.VolumeHealth
	for _, volumeStatus := range page.VolumeStatuses {
		healthStatuses := volumeHealthStatuses(&volumeStatus)
		if len(healthStatuses) == 0 {
			continue
		}
		entries = append(entries, &csi.VolumeHealth{
			VolumeId:       aws.ToString(volumeStatus.VolumeId),
			HealthStatuses: healthStatuses,
		})
	}

	var nextToken string
	if len(page.NextToken) != 0 {
		hash := sha256.Sum256([]byte(page.NextToken))
		nextToken = hex.EncodeToString(hash[:])
		// Cache a copy: a pointer into page would keep the whole page in the cache.
		d.volumeHealthTokens.Set(nextToken, aws.String(page.NextToken))
	}

	return &csi.ControllerListVolumeHealthResponse{
		Entries:   entries,
		NextToken: nextToken,
	}, nil
}

// volumeHealthStatuses maps the results of the EC2 volume status checks to CSI volume health statuses.
// It reads only the status check details: events outlive the condition they describe.
func volumeHealthStatuses(volumeStatus *types.VolumeStatusItem) []*csi.VolumeHealth_VolumeHealthEntry {
	if volumeStatus.VolumeStatus == nil {
		return nil
	}

	var healthStatuses []*csi.VolumeHealth_VolumeHealthEntry
	for _, detail := range volumeStatus.VolumeStatus.Details {
		healthStatus := volumeHealthStatus(detail.Name, aws.ToString(detail.Status))
		if healthStatus != nil {
			healthStatuses = append(healthStatuses, healthStatus)
		}
	}
	return healthStatuses
}

// volumeHealthStatus maps the result of one EC2 volume status check to a CSI volume health status, or returns nil if
// the result is not an adverse condition. Messages are fixed strings because every message change makes the CO patch
// the PVC and reset status.healthStatus.lastTransitionTime.
func volumeHealthStatus(check types.VolumeStatusName, result string) *csi.VolumeHealth_VolumeHealthEntry {
	switch {
	case check == types.VolumeStatusNameIoEnabled && result == cloud.VolumeStatusIOEnabledFailed:
		return &csi.VolumeHealth_VolumeHealthEntry{
			Status:  csi.VolumeHealthErrorType_INACCESSIBLE,
			Reason:  "IODisabled",
			Message: "I/O to the volume is disabled (EC2 volume status check io-enabled: failed)",
		}
	case check == types.VolumeStatusNameIoPerformance && result == cloud.VolumeStatusIOPerformanceStalled:
		return &csi.VolumeHealth_VolumeHealthEntry{
			Status:  csi.VolumeHealthErrorType_INACCESSIBLE,
			Reason:  "IOPerformanceStalled",
			Message: "I/O to the volume is stalled (EC2 volume status check io-performance: stalled)",
		}
	case check == types.VolumeStatusNameIoPerformance && result == cloud.VolumeStatusIOPerformanceSeverelyDegraded:
		return &csi.VolumeHealth_VolumeHealthEntry{
			Status:  csi.VolumeHealthErrorType_DEGRADED,
			Reason:  "IOPerformanceSeverelyDegraded",
			Message: "I/O performance is severely degraded (EC2 volume status check io-performance: severely-degraded)",
		}
	case check == types.VolumeStatusNameIoPerformance && result == cloud.VolumeStatusIOPerformanceDegraded:
		return &csi.VolumeHealth_VolumeHealthEntry{
			Status:  csi.VolumeHealthErrorType_DEGRADED,
			Reason:  "IOPerformanceDegraded",
			Message: "I/O performance is degraded (EC2 volume status check io-performance: degraded)",
		}
	default:
		return nil
	}
}

func isValidVolumeCapabilities(v []*csi.VolumeCapability) bool {
	for _, c := range v {
		if !isValidCapability(c) {
			return false
		}
	}
	return true
}

func isValidCapability(c *csi.VolumeCapability) bool {
	accessMode := c.GetAccessMode().GetMode()

	//nolint:exhaustive
	switch accessMode {
	case SingleNodeWriter:
		return true

	case MultiNodeMultiWriter:
		if isBlock(c) {
			return true
		} else {
			klog.InfoS("isValidCapability: access mode is only supported for block devices", "accessMode", accessMode)
			return false
		}

	default:
		klog.InfoS("isValidCapability: access mode is not supported", "accessMode", accessMode)
		return false
	}
}

func isNodeLocalVolume(volumeID string) bool {
	return strings.HasPrefix(volumeID, NodeLocalVolumeHandlePrefix)
}

func isValidCapabilityForNodeLocal(c *csi.VolumeCapability) bool {
	accessMode := c.GetAccessMode().GetMode()
	return accessMode == SingleNodeWriter || accessMode == MultiNodeMultiWriter
}

func isBlock(capability *csi.VolumeCapability) bool {
	_, isBlk := capability.GetAccessType().(*csi.VolumeCapability_Block)
	return isBlk
}

func isValidVolumeContext(volContext map[string]string) bool {
	// There could be multiple volume attributes in the volumeContext map
	// Validate here case by case
	if partition, ok := volContext[VolumeAttributePartition]; ok {
		partitionInt, err := strconv.ParseInt(partition, 10, 64)
		if err != nil {
			klog.ErrorS(err, "failed to parse partition as int", "partition", partition)
			return false
		}
		if partitionInt < 0 {
			klog.ErrorS(err, "invalid partition config", "partition", partition)
			return false
		}
	}
	return true
}

func (d *ControllerService) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	klog.V(4).InfoS("CreateSnapshot: called", "args", util.SanitizeRequest(req))
	if err := validateCreateSnapshotRequest(req); err != nil {
		return nil, err
	}

	snapshotName := req.GetName()
	volumeID := req.GetSourceVolumeId()
	var outpostArn string

	// check if a request is already in-flight
	if ok := d.inFlight.Insert(snapshotName); !ok {
		msg := fmt.Sprintf(internal.VolumeOperationAlreadyExistsErrorMsg, snapshotName)
		return nil, status.Error(codes.Aborted, msg)
	}
	defer d.inFlight.Delete(snapshotName)

	snapshot, err := d.cloud.GetSnapshotByName(ctx, snapshotName)
	if err != nil && !errors.Is(err, cloud.ErrNotFound) {
		klog.ErrorS(err, "Error looking for the snapshot", "snapshotName", snapshotName)
		return nil, err
	}
	if snapshot != nil {
		if snapshot.SourceVolumeID != volumeID {
			return nil, status.Errorf(codes.AlreadyExists, "Snapshot %s already exists for different volume (%s)", snapshotName, snapshot.SourceVolumeID)
		}
		klog.V(4).InfoS("Snapshot of volume already exists; nothing to do", "snapshotName", snapshotName, "volumeId", volumeID)
		return newCreateSnapshotResponse(snapshot), nil
	}

	snapshotTags := map[string]string{
		cloud.SnapshotNameTagKey: snapshotName,
		cloud.AwsEbsDriverTagKey: isManagedByDriver,
	}

	var vscTags []string
	var fsrAvailabilityZones []string
	vsProps := new(template.VolumeSnapshotProps)
	vsLock := new(cloud.SnapshotLockOptions)
	for key, value := range req.GetParameters() {
		switch strings.ToLower(key) {
		case VolumeSnapshotNameKey:
			vsProps.VolumeSnapshotName = value
		case VolumeSnapshotNamespaceKey:
			vsProps.VolumeSnapshotNamespace = value
		case VolumeSnapshotContentNameKey:
			vsProps.VolumeSnapshotContentName = value
		case FastSnapshotRestoreAvailabilityZones:
			f := strings.ReplaceAll(value, " ", "")
			fsrAvailabilityZones = strings.Split(f, ",")
		case OutpostArnKey:
			if arn.IsARN(value) {
				outpostArn = value
			} else {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid parameter value %s is not a valid arn", value)
			}
		case LockMode:
			vsLock.LockMode = types.LockMode(value)
		case LockDuration:
			lockDuration, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse SnapshotLockDuration: %q", value)
			}
			vsLock.LockDuration = aws.Int32(int32(lockDuration))
		case LockExpirationDate:
			expirationDate, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse SnapshotLockExpirationDate: %q", value)
			}
			vsLock.ExpirationDate = &expirationDate
		case LockCoolOffPeriod:
			lockCoolOffPeriod, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Could not parse SnapshotLockCoolOffPeriod: %q", value)
			}
			vsLock.CoolOffPeriod = aws.Int32(int32(lockCoolOffPeriod))
		default:
			if strings.HasPrefix(key, TagKeyPrefix) {
				vscTags = append(vscTags, value)
			} else {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid parameter key %s for CreateSnapshot", key)
			}
		}
	}

	addTags, err := template.Evaluate(vscTags, vsProps, d.options.WarnOnInvalidTag)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Error interpolating tag value: %v", err)
	}

	if err = validateExtraTags(addTags, d.options.WarnOnInvalidTag); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid tag value: %v", err)
	}

	if d.options.KubernetesClusterID != "" {
		resourceLifecycleTag := ResourceLifecycleTagPrefix + d.options.KubernetesClusterID
		snapshotTags[resourceLifecycleTag] = ResourceLifecycleOwned
		snapshotTags[NameTag] = d.options.KubernetesClusterID + "-dynamic-" + snapshotName
		snapshotTags[ClusterNameTagKey] = d.options.KubernetesClusterID
	}
	maps.Copy(snapshotTags, d.options.ExtraTags)

	maps.Copy(snapshotTags, addTags)

	opts := &cloud.SnapshotOptions{
		Tags:       snapshotTags,
		OutpostArn: outpostArn,
	}

	// Check if the availability zone is supported for fast snapshot restore
	if len(fsrAvailabilityZones) > 0 {
		zones, err := d.cloud.AvailabilityZones(ctx)
		if err != nil {
			klog.ErrorS(err, "failed to get availability zones")
		} else {
			klog.V(4).InfoS("Availability Zones", "zone", zones)
			for _, az := range fsrAvailabilityZones {
				if _, ok := zones[az]; !ok {
					return nil, status.Errorf(codes.InvalidArgument, "Availability zone %s is not supported for fast snapshot restore", az)
				}
			}
		}
	}

	snapshot, err = d.cloud.CreateSnapshot(ctx, volumeID, opts)
	if err != nil {
		if errors.Is(err, cloud.ErrAlreadyExists) {
			return nil, status.Errorf(codes.AlreadyExists, "Snapshot %q already exists", snapshotName)
		} else if errors.Is(err, cloud.ErrLimitExceeded) {
			return nil, status.Errorf(codes.ResourceExhausted, "Could not create snapshot (resource exhausted) %q: %v", snapshotName, err)
		}
		return nil, status.Errorf(codes.Internal, "Could not create snapshot %q: %v", snapshotName, err)
	}

	if len(fsrAvailabilityZones) > 0 {
		_, err := d.cloud.EnableFastSnapshotRestores(ctx, fsrAvailabilityZones, snapshot.SnapshotID)
		if err != nil {
			return nil, d.cleanupSnapshotOnError(ctx, snapshot.SnapshotID, snapshotName, err, "Failed to create Fast Snapshot Restores")
		}
	}

	if vsLock.LockMode != "" || vsLock.LockDuration != nil || vsLock.ExpirationDate != nil || vsLock.CoolOffPeriod != nil {
		vsLock.SnapshotId = &snapshot.SnapshotID
		err := d.cloud.LockSnapshot(ctx, vsLock)
		if err != nil {
			return nil, d.cleanupSnapshotOnError(ctx, snapshot.SnapshotID, snapshotName, err, "Failed to lock snapshot")
		}
	}

	return newCreateSnapshotResponse(snapshot), nil
}

func validateCreateSnapshotRequest(req *csi.CreateSnapshotRequest) error {
	if len(req.GetName()) == 0 {
		return status.Error(codes.InvalidArgument, "Snapshot name not provided")
	}

	volumeID := req.GetSourceVolumeId()
	if len(volumeID) == 0 {
		return status.Error(codes.InvalidArgument, "Snapshot volume source ID not provided")
	}

	if isNodeLocalVolume(volumeID) {
		return status.Error(codes.InvalidArgument, "node-local volumes cannot be snapshotted")
	}
	return nil
}

func (d *ControllerService) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	klog.V(4).InfoS("DeleteSnapshot: called", "args", util.SanitizeRequest(req))
	if err := validateDeleteSnapshotRequest(req); err != nil {
		return nil, err
	}

	snapshotID := req.GetSnapshotId()

	// check if a request is already in-flight
	if ok := d.inFlight.Insert(snapshotID); !ok {
		msg := fmt.Sprintf("DeleteSnapshot for Snapshot %s is already in progress", snapshotID)
		return nil, status.Error(codes.Aborted, msg)
	}
	defer d.inFlight.Delete(snapshotID)

	if _, err := d.cloud.DeleteSnapshot(ctx, snapshotID); err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			klog.V(4).InfoS("DeleteSnapshot: snapshot not found, returning with success")
			return &csi.DeleteSnapshotResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "Could not delete snapshot ID %q: %v", snapshotID, err)
	}

	return &csi.DeleteSnapshotResponse{}, nil
}

func validateDeleteSnapshotRequest(req *csi.DeleteSnapshotRequest) error {
	if len(req.GetSnapshotId()) == 0 {
		return status.Error(codes.InvalidArgument, "Snapshot ID not provided")
	}
	return nil
}

func (d *ControllerService) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	klog.V(4).InfoS("ListSnapshots: called", "args", util.SanitizeRequest(req))
	var snapshots []*cloud.Snapshot

	snapshotID := req.GetSnapshotId()
	if len(snapshotID) != 0 {
		snapshot, err := d.cloud.GetSnapshotByID(ctx, snapshotID)
		if err != nil {
			if errors.Is(err, cloud.ErrNotFound) {
				klog.V(4).InfoS("ListSnapshots: snapshot not found, returning with success")
				return &csi.ListSnapshotsResponse{}, nil
			}
			return nil, status.Errorf(codes.Internal, "Could not get snapshot ID %q: %v", snapshotID, err)
		}
		snapshots = append(snapshots, snapshot)
		response := newListSnapshotsResponse(&cloud.ListSnapshotsResponse{
			Snapshots: snapshots,
		})
		return response, nil
	}

	volumeID := req.GetSourceVolumeId()
	nextToken := req.GetStartingToken()
	maxEntries := req.GetMaxEntries()

	cloudSnapshots, err := d.cloud.ListSnapshots(ctx, volumeID, maxEntries, nextToken)
	if err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			klog.V(4).InfoS("ListSnapshots: snapshot not found, returning with success")
			return &csi.ListSnapshotsResponse{}, nil
		}
		if errors.Is(err, cloud.ErrInvalidMaxResults) {
			return nil, status.Errorf(codes.InvalidArgument, "Error mapping MaxEntries to AWS MaxResults: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "Could not list snapshots: %v", err)
	}

	response := newListSnapshotsResponse(cloudSnapshots)
	return response, nil
}

type volumeTopology struct {
	zone       string
	zoneID     string
	outpostArn string
}

// pickVolumeTopology converts a CSI topology requirement into AWS topology that can be passed to cloud (and ultimately EC2 CreateVolume).
func pickVolumeTopology(requirement *csi.TopologyRequirement, sourceTopology *volumeTopology) (volumeTopology, error) {
	var fallback volumeTopology
	// For clones, instead of falling back to random selection we use the source volume's topology verbatim.
	if sourceTopology != nil {
		fallback = *sourceTopology
	}

	// No topology requirement was passed in at all, let cloud pick a random AZ.
	if requirement == nil {
		return fallback, nil
	}

	// The CSI spec requires that we attempt to use the topologies from preferred in the order they appear:
	// "An SP MUST attempt to make the provisioned volume available using the preferred topologies in order from first to last."
	//
	// CSI requires all preferred topologies are also in requisite, so if we find a valid preferred topology we can stop looking:
	// "If requisite is specified, all topologies in preferred list MUST also be present in the list of requisite topologies."
	//
	// The simplest way to implement this correctly is to loop through the preferred and then requisite topologies in order
	// and accept the first legal topology from the list. On Kubernetes, the first topology in the preferred list will be
	// the topology of the selected node when using WaitForFirstConsumer.
	for _, topology := range slices.Concat(requirement.GetPreferred(), requirement.GetRequisite()) {
		if selected, ok := parseVolumeTopology(topology); ok {
			// If there is a source topology (i.e. clone source), it must be a superset (or match) of the selected topology.
			if sourceTopology != nil {
				_, hasOutpost := topology.GetSegments()[AwsOutpostIDKey]
				if selected.zone != "" && selected.zone != sourceTopology.zone ||
					selected.zoneID != "" && selected.zoneID != sourceTopology.zoneID ||
					hasOutpost && selected.outpostArn != sourceTopology.outpostArn {
					continue
				}
			}
			return selected, nil
		}
	}

	// The CO passed in a set of requisite topologies, but none of them could be used. The CSI spec mandates we MUST fail here:
	// "If the list of requisite topologies is specified and the SP is unable to make the provisioned volume
	// available from any of the requisite topologies it MUST fail the CreateVolume call."
	if len(requirement.GetRequisite()) > 0 {
		return volumeTopology{}, status.Error(codes.ResourceExhausted, "Cannot provision volume with the specified topology constraints")
	}

	// The CO passed in a set of preferred topologies (without any requisite), but none of them could be used.
	// We will let cloud pick a random AZ as if the CO had passed in no topology requirement at all.
	return fallback, nil
}

func parseVolumeTopology(topology *csi.Topology) (volumeTopology, bool) {
	segments := topology.GetSegments()
	// If a topology has both the well-known and deprecated topology zone keys,
	// we use the zone from the well-known key and ignore the deprecated key.
	zone, hasZone := segments[WellKnownZoneTopologyKey]
	if !hasZone {
		zone = segments[ZoneTopologyKey]
	}

	// We allow a topology to contain both an AZ and AZ ID, EC2 will reject if they don't match.
	zoneID := segments[ZoneIDTopologyKey]
	if zone == "" && zoneID == "" {
		// Topologies that do not contain an AZ or AZ ID are illegal, we ignore them.
		return volumeTopology{}, false
	}

	return volumeTopology{
		zone:       zone,
		zoneID:     zoneID,
		outpostArn: BuildOutpostArn(segments),
	}, true
}

func availabilityZonesFromTopologyRequirement(requirement *csi.TopologyRequirement) []cloud.AvailabilityZone {
	var zones []cloud.AvailabilityZone
	seen := make(map[cloud.AvailabilityZone]struct{})
	for _, topology := range slices.Concat(requirement.GetPreferred(), requirement.GetRequisite()) {
		selected, ok := parseVolumeTopology(topology)
		if !ok {
			continue
		}
		zone := cloud.AvailabilityZone{Name: selected.zone, ID: selected.zoneID}
		if _, ok := seen[zone]; ok {
			continue
		}
		seen[zone] = struct{}{}
		zones = append(zones, zone)
	}
	return zones
}

func newCreateVolumeResponse(disk *cloud.Disk, ctx map[string]string) *csi.CreateVolumeResponse {
	var src *csi.VolumeContentSource
	if disk.SnapshotID != "" {
		src = &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: disk.SnapshotID,
				},
			},
		}
	}

	if disk.SourceVolumeID != "" {
		src = &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Volume{
				Volume: &csi.VolumeContentSource_VolumeSource{
					VolumeId: disk.SourceVolumeID,
				},
			},
		}
	}

	commonSegments := map[string]string{}
	outpostArn, err := arn.Parse(disk.OutpostArn)
	if err == nil {
		commonSegments[AwsRegionKey] = outpostArn.Region
		commonSegments[AwsPartitionKey] = outpostArn.Partition
		commonSegments[AwsAccountIDKey] = outpostArn.AccountID
		commonSegments[AwsOutpostIDKey] = strings.ReplaceAll(outpostArn.Resource, "outpost/", "")
	}
	pluginSegments := map[string]string{}
	if p := plugin.GetPlugin(); p != nil {
		pluginSegments = p.GetDiskTopologySegments()
	}

	topologies := make([]*csi.Topology, 0, len(disk.StandbyZones)+1)
	if len(disk.StandbyZones) == 0 {
		segments := maps.Clone(commonSegments)
		segments[WellKnownZoneTopologyKey] = disk.AvailabilityZone
		maps.Copy(segments, pluginSegments)
		topologies = append(topologies, &csi.Topology{Segments: segments})
	} else {
		zones := append([]cloud.AvailabilityZone{{
			Name: disk.AvailabilityZone,
			ID:   disk.AvailabilityZoneID,
		}}, disk.StandbyZones...)
		for _, zone := range zones {
			segments := maps.Clone(commonSegments)
			maps.Copy(segments, availabilityZoneTopologySegments(zone))
			maps.Copy(segments, pluginSegments)
			topologies = append(topologies, &csi.Topology{Segments: segments})
		}
	}

	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:           disk.VolumeID,
			CapacityBytes:      util.GiBToBytes(disk.CapacityGiB),
			VolumeContext:      ctx,
			AccessibleTopology: topologies,
			ContentSource:      src,
		},
	}
}

func availabilityZoneTopologySegments(zone cloud.AvailabilityZone) map[string]string {
	if zone.Name != "" {
		return map[string]string{WellKnownZoneTopologyKey: zone.Name}
	}
	return map[string]string{ZoneIDTopologyKey: zone.ID}
}

func newCreateSnapshotResponse(snapshot *cloud.Snapshot) *csi.CreateSnapshotResponse {
	ts := timestamppb.New(snapshot.CreationTime)

	return &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId:     snapshot.SnapshotID,
			SourceVolumeId: snapshot.SourceVolumeID,
			SizeBytes:      util.GiBToBytes(snapshot.Size),
			CreationTime:   ts,
			ReadyToUse:     snapshot.ReadyToUse,
		},
	}
}

func newListSnapshotsResponse(cloudResponse *cloud.ListSnapshotsResponse) *csi.ListSnapshotsResponse {
	entries := make([]*csi.ListSnapshotsResponse_Entry, 0, len(cloudResponse.Snapshots))
	for _, snapshot := range cloudResponse.Snapshots {
		snapshotResponseEntry := newListSnapshotsResponseEntry(snapshot)
		entries = append(entries, snapshotResponseEntry)
	}
	return &csi.ListSnapshotsResponse{
		Entries:   entries,
		NextToken: cloudResponse.NextToken,
	}
}

func newListSnapshotsResponseEntry(snapshot *cloud.Snapshot) *csi.ListSnapshotsResponse_Entry {
	ts := timestamppb.New(snapshot.CreationTime)

	return &csi.ListSnapshotsResponse_Entry{
		Snapshot: &csi.Snapshot{
			SnapshotId:     snapshot.SnapshotID,
			SourceVolumeId: snapshot.SourceVolumeID,
			SizeBytes:      util.GiBToBytes(snapshot.Size),
			CreationTime:   ts,
			ReadyToUse:     snapshot.ReadyToUse,
		},
	}
}

func getVolSizeBytes(req *csi.CreateVolumeRequest) (int64, error) {
	var volSizeBytes int64
	capRange := req.GetCapacityRange()
	if capRange == nil {
		volSizeBytes = cloud.DefaultVolumeSize
	} else {
		volSizeBytes = util.RoundUpBytes(capRange.GetRequiredBytes())
		maxVolSize := capRange.GetLimitBytes()
		if maxVolSize > 0 && maxVolSize < volSizeBytes {
			return 0, status.Error(codes.InvalidArgument, "After round-up, volume size exceeds the limit specified")
		}
	}
	return volSizeBytes, nil
}

// BuildOutpostArn returns the string representation of the outpost ARN from the given csi.TopologyRequirement.segments.
func BuildOutpostArn(segments map[string]string) string {
	if len(segments[AwsPartitionKey]) == 0 {
		return ""
	}

	if len(segments[AwsRegionKey]) == 0 {
		return ""
	}
	if len(segments[AwsOutpostIDKey]) == 0 {
		return ""
	}
	if len(segments[AwsAccountIDKey]) == 0 {
		return ""
	}

	return fmt.Sprintf("arn:%s:outposts:%s:%s:outpost/%s",
		segments[AwsPartitionKey],
		segments[AwsRegionKey],
		segments[AwsAccountIDKey],
		segments[AwsOutpostIDKey],
	)
}

func validateFormattingOption(volumeCapabilities []*csi.VolumeCapability, paramName string, fsConfigs map[string]fileSystemConfig) error {
	for _, volCap := range volumeCapabilities {
		if isBlock(volCap) {
			return status.Error(codes.InvalidArgument, fmt.Sprintf("Cannot use %s with block volume", paramName))
		}

		mountVolume := volCap.GetMount()
		if mountVolume == nil {
			return status.Error(codes.InvalidArgument, "CreateVolume: mount is nil within volume capability")
		}

		fsType := mountVolume.GetFsType()
		if supported := fsConfigs[fsType].isParameterSupported(paramName); !supported {
			return status.Errorf(codes.InvalidArgument, "Cannot use %s with fstype %s", paramName, fsType)
		}
	}

	return nil
}

func isTrue(value string) bool {
	return value == trueStr
}

// validateBooleanParameter rejects values other than "true" and "false"
// for boolean parameters. Without this check, isTrue silently treats any
// other value (for example a typo such as "ture") as false, which can
// provision a volume without the requested property, such as encryption.
// Non-boolean parameters are left to their own validation.
func validateBooleanParameter(key, value string) error {
	switch strings.ToLower(key) {
	case AllowAutoIOPSIncreaseOnModifyKey, AllowAutoIOPSPerGBIncreaseKey,
		BlockAttachUntilInitializedKey, EncryptedKey, Ext4BigAllocKey,
		Ext4EncryptionSupportKey:
	default:
		return nil
	}
	if value != trueStr && value != "false" {
		return status.Errorf(codes.InvalidArgument, "invalid value %q for parameter %q: must be %q or %q", value, key, trueStr, "false")
	}
	return nil
}

func (d *ControllerService) cleanupSnapshotOnError(ctx context.Context, snapshotID, snapshotName string, originalErr error, errorMsg string) error {
	if _, deleteErr := d.cloud.DeleteSnapshot(ctx, snapshotID); deleteErr != nil {
		return status.Errorf(codes.Internal, "Could not delete snapshot ID %q: %v", snapshotName, deleteErr)
	}
	return status.Errorf(codes.Internal, "%s for snapshot ID %q: %v", errorMsg, snapshotName, originalErr)
}
