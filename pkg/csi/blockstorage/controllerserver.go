/*
Copyright 2017 The Kubernetes Authors.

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

package blockstorage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/go-viper/mapstructure/v2"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	sharedcsi "github.com/stackitcloud/cloud-provider-stackit/pkg/csi"
	"github.com/stackitcloud/cloud-provider-stackit/pkg/csi/util"
	stackitclient "github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/client"
	"github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/stackiterrors"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

type controllerServer struct {
	Driver   *Driver
	Instance stackitclient.IaaSClient
	csi.UnimplementedControllerServer
}

type stackitParameterConfig struct {
	PerformanceClass  *string `mapstructure:"type,omitempty"`
	AvailabilityZone  *string `mapstructure:"availability,omitempty"`
	Encrypted         *string `mapstructure:"encrypted,omitempty"`
	KMSKeyringID      *string `mapstructure:"kmsKeyringID,omitempty"`
	KMSKeyID          *string `mapstructure:"kmsKeyID,omitempty"`
	KMSKeyVersion     *string `mapstructure:"kmsKeyVersion,omitempty"`
	KMSServiceAccount *string `mapstructure:"kmsServiceAccount,omitempty"`
	// optional - IaaS will set this value to the projectID of the volume, this is only relevant in case the KMS is in a different project
	KMSProjectID *string `mapstructure:"kmsProjectID,omitempty"`
}

func (c stackitParameterConfig) parseEncrypted() (bool, error) {
	if c.Encrypted == nil {
		return false, nil
	}
	return strconv.ParseBool(*c.Encrypted)
}

const (
	snapshotTypeSnapshot = "snapshot"
	snapshotTypeBackup   = "backup"
)

// createVolumeWaitBackoff spans ~20m (10s initial, up to ~3m at step 22) without Cap so
// ExponentialBackoffWithContext is bounded by the csi-provisioner ctx deadline rather than
// cutting off early while still polling fast volumes quickly.
var createVolumeWaitBackoff = wait.Backoff{
	Duration: 10 * time.Second,
	Factor:   1.15,
	Steps:    22,
}

func (cs *controllerServer) validateVolumeCapabilities(req []*csi.VolumeCapability) error {
	for _, volCap := range req {
		if volCap.GetAccessMode().GetMode() != cs.Driver.vcap[0].GetMode() {
			return fmt.Errorf("volume access mode %s not supported", volCap.GetAccessMode().GetMode().String())
		}
	}
	return nil
}

//nolint:gocyclo,funlen // This function is complex and should be broken down further, but it's ok for now.
func (cs *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	klog.V(4).Infof("CreateVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	if cs.Driver.blockVolumeCreation {
		return nil, status.Errorf(codes.Unimplemented, "The %s driver is update/read-only mode please migrate to the new driver", legacyDriverName)
	}

	// Volume Name
	volName := req.GetName()
	volCapabilities := req.GetVolumeCapabilities()
	volParams, err := createParameterConfig(req.GetParameters())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if volName == "" {
		return nil, status.Error(codes.InvalidArgument, "[CreateVolume] missing Volume Name")
	}

	if volCapabilities == nil {
		return nil, status.Error(codes.InvalidArgument, "[CreateVolume] missing Volume capability")
	}

	if err := cs.validateVolumeCapabilities(volCapabilities); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Volume Size - Default is 1 GiB
	volSizeBytes := 1 * util.GIBIBYTE
	if req.GetCapacityRange() != nil {
		volSizeBytes = req.GetCapacityRange().GetRequiredBytes()
	}
	volSizeGB := util.RoundUpSize(volSizeBytes, util.GIBIBYTE)

	var volAvailability string
	// First check if volAvailability is already specified, if not, get preferred from topology
	// Required, in case volume AZ is different from node AZ
	volAvailability = ptr.Deref(volParams.AvailabilityZone, "")
	if volAvailability == "" {
		accessibleTopologyReq := req.GetAccessibilityRequirements()
		// Check from topology
		if accessibleTopologyReq != nil {
			volAvailability = sharedcsi.GetAZFromTopology(activeTopologyKey(cs.Driver.legacyDriver), accessibleTopologyReq)
		}
	}

	// Verify a volume with the provided name doesn't already exist for this tenant
	vols, err := cloud.GetVolumesByName(ctx, volName)
	if err != nil {
		klog.Errorf("Failed to query for existing Volume during CreateVolume: %v", err)
		return nil, status.Errorf(codes.Internal, "Failed to get volumes: %v", err)
	}

	if len(vols) > 1 {
		klog.V(3).Infof("found multiple existing volumes with selected name (%s) during create", volName)
		return nil, status.Error(codes.Internal, "Multiple volumes reported by Cinder with same name")
	}

	if len(vols) == 1 {
		return cs.handleExistingVolume(ctx, &vols[0], volSizeGB)
	}

	// Volume Create
	// TODO: Use once IaaS has extended the label regex to allow for forward slashes and dots
	// properties := map[string]string{driverClusterIDKey(): cs.Driver.clusterID}
	properties := map[string]string{}
	// Tag volume with metadata if present: https://github.com/kubernetes-csi/external-provisioner/pull/399
	for _, mKey := range sharedcsi.RecognizedCSIProvisionerParams {
		if v, ok := req.Parameters[mKey]; ok {
			properties[mKey] = v
		}
	}

	source, sourceEncrypted, err := cs.resolveVolumeSource(ctx, req.GetVolumeContentSource(), volAvailability)
	if err != nil {
		return nil, err
	}

	opts, err := buildCreateVolumePayload(volName, volSizeGB, volAvailability, volParams, source, sourceEncrypted)
	if err != nil {
		return nil, err
	}

	vol, err := cloud.CreateVolume(ctx, *opts)
	if err != nil {
		klog.Errorf("Failed to CreateVolume: %v", err)
		return nil, status.Errorf(codes.Internal, "CreateVolume failed with error %v", err)
	}

	updatedVol, err := cs.waitForVolumeAvailable(ctx, vol.GetId())
	if err != nil {
		return nil, err
	}
	if updatedVol != nil {
		vol = updatedVol
	}

	klog.V(4).Infof("CreateVolume: Successfully created volume %s in Availability Zone: %s of size %d GiB", vol.GetId(), vol.AvailabilityZone, vol.GetSize())

	return cs.getCreateVolumeResponse(vol), nil
}

func (cs *controllerServer) handleExistingVolume(ctx context.Context, volume *iaas.Volume, volSizeGB int64) (*csi.CreateVolumeResponse, error) {
	if volSizeGB != volume.GetSize() {
		return nil, status.Error(codes.AlreadyExists, "Volume Already exists with same name and different capacity")
	}

	switch {
	case volume.GetStatus() == stackitclient.VolumeAvailableStatus:
		klog.V(4).Infof("Volume %s already exists in Availability Zone: %s of size %d GiB", volume.GetId(), volume.GetAvailabilityZone(), volume.GetSize())
		return cs.getCreateVolumeResponse(volume), nil
	case stackitclient.IsVolumeProvisioning(volume.GetStatus()):
		klog.V(4).Infof("Volume %s already exists in provisioning state (%s), waiting for it to become available", volume.GetId(), volume.GetStatus())
		updatedVol, err := cs.waitForVolumeAvailable(ctx, volume.GetId())
		if err != nil {
			return nil, err
		}
		if updatedVol != nil {
			volume = updatedVol
		}
		klog.V(4).Infof("Volume %s became available in Availability Zone: %s of size %d GiB", volume.GetId(), volume.GetAvailabilityZone(), volume.GetSize())
		return cs.getCreateVolumeResponse(volume), nil
	default:
		if cs.Driver.deleteVolumesInErrorState {
			cs.deleteVolumeInError(ctx, volume)
		}
		return nil, status.Errorf(codes.Internal, "Volume %s is not in available state (status: %s)", volume.GetId(), volume.GetStatus())
	}
}

func (cs *controllerServer) waitForVolumeAvailable(ctx context.Context, volumeID string) (*iaas.Volume, error) {
	targetStatus := []string{stackitclient.VolumeAvailableStatus}
	updatedVol, err := cs.Instance.WaitVolumeTargetStatusWithCustomBackoff(ctx, volumeID, targetStatus, createVolumeWaitBackoff)
	if err != nil {
		klog.Errorf("Failed to WaitVolumeTargetStatus of volume %s: %v", volumeID, err)
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Errorf(codes.Internal, "CreateVolume Volume %s failed getting available in time: %v", volumeID, err)
	}
	return updatedVol, nil
}

// resolveVolumeSource checks all possible content sources for a new volume (snapshot/backup/other volume)
// and returns the actually configured source and its encryption state. snapshot/backup are preferred over another volume.
func (cs *controllerServer) resolveVolumeSource(ctx context.Context, content *csi.VolumeContentSource, volAvailability string) (source *iaas.VolumeSource, sourceEncrypted bool, err error) {
	switch {
	case content.GetSnapshot() != nil:
		return cs.resolveSnapshotOrBackupSource(ctx, content.GetSnapshot().GetSnapshotId(), volAvailability)
	case content.GetVolume() != nil:
		return cs.resolveVolumeCloneSource(ctx, content.GetVolume().GetVolumeId(), volAvailability)
	default:
		return nil, false, nil
	}
}

func (cs *controllerServer) resolveSnapshotOrBackupSource(ctx context.Context, sourceID, volAvailability string) (source *iaas.VolumeSource, sourceEncrypted bool, err error) {
	// Kubernetes does not distinguish snapshots and backups: the ID is looked up as a
	// snapshot first and as a backup only if no snapshot with this ID exists.
	snap, err := cs.Instance.GetSnapshot(ctx, sourceID)
	if stackiterrors.IsNotFound(err) {
		return cs.resolveBackupSource(ctx, sourceID)
	}
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "Failed to retrieve the source snapshot %s: %v", sourceID, err)
	}
	if snap.GetStatus() != stackitclient.SnapshotReadyStatus {
		return nil, false, status.Errorf(codes.Unavailable, "The source snapshot %s is not yet available. status: %s", sourceID, snap.GetStatus())
	}
	if snap.GetAvailabilityZone() != volAvailability {
		return nil, false, status.Errorf(codes.ResourceExhausted, "Volume must be in the same availability zone as source snapshot. Got %s Required: %s", volAvailability, snap.GetAvailabilityZone())
	}
	return &iaas.VolumeSource{Id: sourceID, Type: string(stackitclient.SnapshotSource)}, snap.GetEncrypted(), nil
}

func (cs *controllerServer) resolveBackupSource(ctx context.Context, sourceID string) (source *iaas.VolumeSource, sourceEncrypted bool, err error) {
	back, err := cs.Instance.GetBackup(ctx, sourceID)
	if stackiterrors.IsNotFound(err) {
		return nil, false, status.Errorf(codes.NotFound, "Cannot find the source snapshot or backup with ID %s", sourceID)
	}
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "Failed to retrieve the source snapshot or backup with ID %s: %v", sourceID, err)
	}
	if back.GetStatus() != stackitclient.BackupReadyStatus {
		return nil, false, status.Errorf(codes.Unavailable, "The source backup %s is not yet available. status: %s", sourceID, back.GetStatus())
	}
	return &iaas.VolumeSource{Id: sourceID, Type: string(stackitclient.BackupSource)}, back.GetEncrypted(), nil
}

func (cs *controllerServer) resolveVolumeCloneSource(ctx context.Context, sourceID, volAvailability string) (source *iaas.VolumeSource, sourceEncrypted bool, err error) {
	sourceVolume, err := cs.Instance.GetVolume(ctx, sourceID)
	if stackiterrors.IsNotFound(err) {
		return nil, false, status.Errorf(codes.NotFound, "Source Volume %s not found", sourceID)
	}
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "Failed to retrieve the source volume %s: %v", sourceID, err)
	}
	if sourceVolume.AvailabilityZone != volAvailability {
		return nil, false, status.Errorf(codes.ResourceExhausted, "Volume must be in the same availability zone as source Volume. Got %s Required: %s", volAvailability, sourceVolume.AvailabilityZone)
	}
	return &iaas.VolumeSource{Id: sourceID, Type: string(stackitclient.VolumeSource)}, sourceVolume.GetEncrypted(), nil
}

func (cs *controllerServer) deleteVolumeInError(ctx context.Context, vol *iaas.Volume) {
	if vol == nil {
		return
	}

	// only check for "ERROR" status
	// these are unknown issue worth a recreation of the volume
	// other errors are defined and not solveable by a recreation
	if vol.GetStatus() != stackitclient.VolumeErrorStatus {
		return
	}

	cloud := cs.Instance
	klog.Warningf("Volume %s entered ERROR status, attempting cleanup deletion...", vol.GetId())
	if deleteErr := cloud.DeleteVolume(ctx, vol.GetId()); deleteErr != nil {
		klog.Errorf("Failed to delete erroneous volume %s: %v", vol.GetId(), deleteErr)
		return
	}

	klog.Infof("Successfully deleted erroneous volume %s", vol.GetId())
}

func buildCreateVolumePayload(volName string, volSizeGB int64, volAvailability string, volParams stackitParameterConfig, source *iaas.VolumeSource, sourceEncrypted bool) (*iaas.CreateVolumePayload, error) {
	opts := &iaas.CreateVolumePayload{
		Name:             new(volName),
		PerformanceClass: volParams.PerformanceClass,
		Size:             new(volSizeGB),
		AvailabilityZone: volAvailability,
		//TODO: IaaS API does not allow dots or slashes. Additionally we would like to actually use metadata/annotations
		//Labels:           new(util.ConvertMapStringToInterface(properties)),
	}

	// Only set CreateVolumePayload.Source when actually creating volume from source/snapshot/backup
	if source != nil {
		if source.Type == string(stackitclient.SnapshotSource) || source.Type == string(stackitclient.VolumeSource) {
			// Changing the performance class while restoring from Snapshot or Volume is not supported
			opts.PerformanceClass = nil
		}
		klog.V(4).Infof("Creating volume from %s source", source.Type)
		opts.Source = source
	}

	// A volume created from a content source (backup, snapshot or volume) inherits its
	// encryption from that source; IaaS sets it. We MUST never send EncryptionParameters
	// for such a restore. Only a fresh volume (i.e. without a source) takes encryption parameters.
	encrypted, err := volParams.parseEncrypted()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "parameter encrypted must be of type boolean")
	}
	if source != nil && encrypted != sourceEncrypted {
		return nil, status.Errorf(codes.InvalidArgument, "parameter encrypted must be %t because the new volume inherits the encryption configuration of the given source", sourceEncrypted)
	}

	if encrypted {
		if source == nil {
			klog.V(1).Infof("CreateVolume: setting up encryption parameters, encrypted: %t", encrypted)
			if err := setVolumeEncryptionParameters(opts, volParams); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "Failed to set volume encryption parameters: %v", err)
			}
		} else {
			klog.V(1).Infof("CreateVolume: no encryption parameters for volume source type %v", source.Type)
		}
	}

	return opts, nil
}

func setVolumeEncryptionParameters(opts *iaas.CreateVolumePayload, volParams stackitParameterConfig) error {
	err := validateEncryptionConfig(volParams)
	if err != nil {
		return err
	}

	kmsKeyVersionInt, err := strconv.Atoi(*volParams.KMSKeyVersion)
	if err != nil {
		return errors.New("parameter kmsKeyVersion must be of type integer")
	}

	encryptionConfig := &iaas.VolumeEncryptionParameter{
		KekKeyId:       *volParams.KMSKeyID,
		KekKeyVersion:  int64(kmsKeyVersionInt),
		KekKeyringId:   *volParams.KMSKeyringID,
		ServiceAccount: *volParams.KMSServiceAccount,
	}

	if volParams.KMSProjectID != nil {
		encryptionConfig.KekProjectId = volParams.KMSProjectID
	}

	opts.EncryptionParameters = encryptionConfig
	return nil
}

func validateEncryptionConfig(volParams stackitParameterConfig) error {
	if volParams.PerformanceClass == nil {
		return errors.New("parameter type must be set for encrypted volumes")
	}
	if volParams.KMSServiceAccount == nil {
		return errors.New("parameter kmsServiceAccount must be set for encrypted volumes")
	}
	if volParams.KMSKeyID == nil {
		return errors.New("parameter kmsKeyID must be set for encrypted volumes")
	}
	if volParams.KMSKeyringID == nil {
		return errors.New("parameter kmsKeyringID must be set for encrypted volumes")
	}
	if volParams.KMSKeyVersion == nil {
		return errors.New("parameter kmsKeyVersion must be set for encrypted volumes")
	}
	return nil
}

func (cs *controllerServer) ControllerModifyVolume(_ context.Context, _ *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	klog.V(4).Infof("DeleteVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	// Volume Delete
	volID := req.GetVolumeId()
	if volID == "" {
		return nil, status.Error(codes.InvalidArgument, "DeleteVolume Volume ID must be provided")
	}
	err := cloud.DeleteVolume(ctx, volID)
	if err != nil {
		if stackiterrors.IsNotFound(err) {
			klog.V(3).Infof("Volume %s is already deleted.", volID)
			return &csi.DeleteVolumeResponse{}, nil
		}
		klog.Errorf("Failed to DeleteVolume: %v", err)
		return nil, status.Errorf(codes.Internal, "DeleteVolume failed with error %v", err)
	}

	klog.V(4).Infof("DeleteVolume: Successfully deleted volume %s", volID)

	return &csi.DeleteVolumeResponse{}, nil
}

func (cs *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	klog.V(4).Infof("ControllerPublishVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	// Volume Attach
	instanceID := req.GetNodeId()
	volumeID := req.GetVolumeId()
	volumeCapability := req.GetVolumeCapability()

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "[ControllerPublishVolume] Volume ID must be provided")
	}
	if instanceID == "" {
		return nil, status.Error(codes.InvalidArgument, "[ControllerPublishVolume] Instance ID must be provided")
	}
	if volumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "[ControllerPublishVolume] Volume capability must be provided")
	}

	// No pre-checks: IaaS validates the request (volume/server existence, state,
	// attach limits) and returns the corresponding error from the attach API.
	payload := iaas.AddVolumeToServerPayload{
		DeleteOnTermination: new(false),
	}
	switch err := cloud.AttachVolume(ctx, instanceID, volumeID, payload); {
	case err == nil:
	case stackiterrors.IsTooManyDevicesError(err):
		return nil, status.Errorf(codes.ResourceExhausted, "[ControllerPublishVolume] Server can't accept any more volumes, all PCIe lanes are exhausted: %v", err)
	case stackiterrors.IsNotFound(err):
		return nil, status.Errorf(codes.NotFound, "[ControllerPublishVolume] volume %s or server %s not found: %v", volumeID, instanceID, err)
	case stackiterrors.IsConflict(err):
		// A 409 means "volume already attached to a different server".
		// If the volume is already attached to our own server and in the correct state, we would get a 200.
		return nil, status.Errorf(codes.FailedPrecondition, "[ControllerPublishVolume] volume %s or server %s is in the wrong state, or the volume is attached to another server: %v", volumeID, instanceID, err)
	default:
		klog.Errorf("Failed to AttachVolume: %v", err)
		return nil, status.Errorf(codes.Internal, "[ControllerPublishVolume] Attach Volume failed with error: %v", err)
	}

	err := cloud.WaitDiskAttached(ctx, instanceID, volumeID)
	if err != nil {
		klog.Errorf("Failed to WaitDiskAttached: %v", err)
		return nil, status.Errorf(codes.Internal, "[ControllerPublishVolume] failed to attach volume: %v", err)
	}

	klog.V(4).Infof("ControllerPublishVolume %s on %s is successful", volumeID, instanceID)

	return &csi.ControllerPublishVolumeResponse{}, nil
}

func (cs *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) { //nolint:lll // looks weird when shortened
	klog.V(4).Infof("ControllerUnpublishVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	// Volume Detach
	instanceID := req.GetNodeId()
	volumeID := req.GetVolumeId()

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "[ControllerUnpublishVolume] Volume ID must be provided")
	}

	// No server existence pre-check: IaaS returns not-found when the server (or the
	// attachment) is already gone, which we treat as a successful detach below.
	switch err := cloud.DetachVolume(ctx, instanceID, volumeID); {
	case err == nil:
	case stackiterrors.IsNotFound(err):
		klog.V(3).Infof("ControllerUnpublishVolume assuming volume %s is detached, because it does not exist", volumeID)
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	case stackiterrors.IsInvalidError(err):
		// IaaS rejects the detach of an already detached volume (status AVAILABLE) with 400. WaitDiskDetached verifies the actual state.
		klog.V(4).Infof("[ControllerUnpublishVolume] DetachVolume %s from %s rejected, verifying attachment state: %v", volumeID, instanceID, err)
	default:
		klog.Errorf("Failed to DetachVolume: %v", err)
		return nil, status.Errorf(codes.Internal, "ControllerUnpublishVolume Detach Volume failed with error %v", err)
	}

	err := cloud.WaitDiskDetached(ctx, instanceID, volumeID)
	if err != nil {
		klog.Errorf("Failed to WaitDiskDetached: %v", err)
		if stackiterrors.IsNotFound(err) {
			klog.V(3).Infof("ControllerUnpublishVolume assuming volume %s is detached, because it was deleted in the meanwhile", volumeID)
			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "ControllerUnpublishVolume failed with error %v", err)
	}

	klog.V(4).Infof("ControllerUnpublishVolume %s on %s", volumeID, instanceID)

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (cs *controllerServer) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	klog.V(4).Infof("ListVolumes: called with %+#v request", req)

	if req.GetStartingToken() != "" {
		return nil, status.Error(codes.Aborted, "starting_token is not supported")
	}

	if req.MaxEntries < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "[ListVolumes] Invalid max entries request %v, must not be negative ", req.MaxEntries)
	}
	maxEntries := int(req.MaxEntries)
	var err error

	cloud := cs.Instance

	var volumeList []iaas.Volume
	// TODO: There is not pagination for listing volumes so we will just pass empty to startingToken
	// It's not used anyway.
	volumeList, _, err = cloud.ListVolumes(ctx, maxEntries, "")
	if err != nil {
		klog.Errorf("Failed to ListVolumes: %v", err)
		if stackiterrors.IsInvalidError(err) {
			return nil, status.Errorf(codes.Aborted, "[ListVolumes] Invalid request: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "ListVolumes failed with error %v", err)
	}
	volumeEntries := createVolumeEntries(volumeList)

	klog.V(4).Infof("ListVolumes: completed with %d entries", len(volumeEntries))
	return &csi.ListVolumesResponse{
		Entries:   volumeEntries,
		NextToken: "",
	}, nil
}

//nolint:gocyclo,funlen // This function is complex and should be broken down further, but it's ok for now.
func (cs *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	klog.V(4).Infof("CreateSnapshot: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	if cs.Driver.blockVolumeCreation {
		return nil, status.Errorf(codes.Unimplemented, "The %s driver is update/read-only mode please migrate to the new driver", legacyDriverName)
	}

	name := req.Name
	volumeID := req.GetSourceVolumeId()
	snapshotType := req.Parameters[stackitclient.SnapshotType]
	filters := map[string]string{"Name": name}
	backupMaxDurationSecondsPerGB := stackitclient.BackupMaxDurationSecondsPerGBDefault

	// Current time, used for CreatedAt
	var ctime *timestamppb.Timestamp
	// Size of the created snapshot, used to calculate the amount of time to wait for the backup to finish
	var snapSize int64
	// If true, skips creating a snapshot because a backup already exists
	var backupAlreadyExists bool
	var snap *iaas.Snapshot
	var backup *iaas.Backup
	var backups []iaas.Backup
	var err error

	// Set snapshot type to 'snapshot' by default
	if snapshotType == "" {
		snapshotType = snapshotTypeSnapshot
	}

	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "Snapshot name must be provided in CreateSnapshot request")
	}

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "VolumeID must be provided in CreateSnapshot request")
	}

	// Verify snapshot type has a valid value
	if snapshotType != snapshotTypeSnapshot && snapshotType != snapshotTypeBackup {
		return nil, status.Error(codes.InvalidArgument, "Snapshot type must be 'backup', 'snapshot' or not defined")
	}

	// Prechecks in case of a backup
	if snapshotType == snapshotTypeBackup {
		// Get a list of backups with the provided name
		backups, err = cloud.ListBackups(ctx, filters)
		if err != nil {
			klog.Errorf("Failed to query for existing Backup during CreateSnapshot: %v", err)
			return nil, status.Error(codes.Internal, "Failed to get backups")
		}
		// If more than one backup with the provided name exists, fail
		if len(backups) > 1 {
			klog.Errorf("found multiple existing backups with selected name (%s) during create", name)
			return nil, status.Error(codes.Internal, "Multiple backups reported by Cinder with same name")
		}

		if len(backups) == 1 {
			backup = &backups[0]
			// Verify the existing backup has the same VolumeID, otherwise it belongs to another volume
			if *backup.VolumeId != volumeID {
				klog.Errorf("found existing backup for volumeID (%s) but different source volume ID (%s)", volumeID, *backup.VolumeId)
				return nil, status.Error(codes.AlreadyExists, "Backup with given name already exists, with different source volume ID")
			}

			// If a backup of the volume already exists, skip creating the snapshot
			backupAlreadyExists = true
			klog.V(3).Infof("Found existing backup %s from volume with ID: %s", name, volumeID)
		}

		// Get the max duration to wait in seconds per GB of snapshot and fail if parsing fails
		if item, ok := (req.Parameters)[stackitclient.BackupMaxDurationPerGB]; ok {
			backupMaxDurationSecondsPerGB, err = strconv.Atoi(item)
			if err != nil {
				klog.Errorf("Setting backup-max-duration-seconds-per-gb failed due to a parsing error: %v", err)
				return nil, status.Error(codes.Internal, "Failed to parse backup-max-duration-seconds-per-gb")
			}
		}
	}

	// Create the snapshot if the backup does not already exist and wait for it to be ready
	if !backupAlreadyExists {
		snap, err = cs.createSnapshot(ctx, name, volumeID, req.Parameters)
		if err != nil {
			return nil, err
		}

		ctime = timestamppb.New(*snap.CreatedAt)
		if err = ctime.CheckValid(); err != nil {
			klog.Errorf("Error to convert time to timestamp: %v", err)
		}

		snap.Status, err = cloud.WaitSnapshotReady(ctx, *snap.Id)
		if err != nil {
			klog.Errorf("Failed to WaitSnapshotReady: %v", err)
			return nil, status.Errorf(codes.Internal, "CreateSnapshot failed with error: %v. Current snapshot status: %v", err, snap.Status)
		}

		snapSize = *snap.Size
	}

	// Early exit
	if snapshotType == snapshotTypeSnapshot {
		return &csi.CreateSnapshotResponse{
			Snapshot: &csi.Snapshot{
				SnapshotId:     *snap.Id,
				SizeBytes:      *snap.Size * util.GIBIBYTE,
				SourceVolumeId: snap.VolumeId,
				CreationTime:   ctime,
				ReadyToUse:     true,
			},
		}, nil
	}

	// snapshotType == backup
	// If snapshotType is 'backup', create a backup from the snapshot and delete the snapshot.
	if !backupAlreadyExists {
		backup, err = cs.createBackup(ctx, cloud, name, volumeID, snap, req.Parameters)
		if err != nil {
			return nil, err
		}
	}

	ctime = timestamppb.New(*backup.CreatedAt)
	if err := ctime.CheckValid(); err != nil {
		klog.Errorf("Error to convert time to timestamp: %v", err)
	}

	backup.Status, err = cloud.WaitBackupReady(ctx, *backup.Id, snapSize, backupMaxDurationSecondsPerGB)
	if err != nil {
		klog.Errorf("Failed to WaitBackupReady: %v", err)
		return nil, status.Error(codes.Internal, fmt.Sprintf("CreateBackup failed with error %v. Current backups status: %s", err, *backup.Status))
	}

	// Necessary to get all the backup information, including size.
	backup, err = cloud.GetBackup(ctx, *backup.Id)
	if err != nil {
		klog.Errorf("Failed to GetBackupByID after backup creation: %v", err)
		return nil, status.Error(codes.Internal, fmt.Sprintf("GetBackupByID failed with error %v", err))
	}

	err = cloud.DeleteSnapshot(ctx, *backup.SnapshotId)
	if err != nil && !stackiterrors.IsNotFound(err) {
		klog.Errorf("Failed to DeleteSnapshot: %v", err)
		return nil, status.Error(codes.Internal, fmt.Sprintf("DeleteSnapshot failed with error %v", err))
	}

	return &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId:     *backup.Id,
			SizeBytes:      *backup.Size * util.GIBIBYTE,
			SourceVolumeId: *backup.VolumeId,
			CreationTime:   ctime,
			ReadyToUse:     true,
		},
	}, nil
}

func (cs *controllerServer) createSnapshot(ctx context.Context, name, volumeID string, parameters map[string]string) (*iaas.Snapshot, error) {
	filters := map[string]string{}
	filters["Name"] = name

	// List existing snapshots with the same name
	snapshots, _, err := cs.Instance.ListSnapshots(ctx, filters)
	if err != nil {
		klog.Errorf("Failed to query for existing Snapshot during CreateSnapshot: %v", err)
		return nil, status.Error(codes.Internal, "Failed to get snapshots")
	}

	// If more than one snapshot with the provided name exists, fail
	if len(snapshots) > 1 {
		klog.Errorf("found multiple existing snapshots with selected name (%s) during create", name)

		return nil, status.Error(codes.Internal, "Multiple snapshots reported by Cinder with same name")
	}

	// Verify a snapshot with the provided name doesn't already exist for this tenant
	if len(snapshots) == 1 {
		snap := &snapshots[0]
		if snap.VolumeId != volumeID {
			return nil, status.Error(codes.AlreadyExists, "Snapshot with given name already exists, with different source volume ID")
		}

		// If the snapshot for the correct volume already exists, return it
		klog.V(3).Infof("Found existing snapshot %s from volume with ID: %s", name, volumeID)
		return snap, nil
	}

	// Add cluster ID to the snapshot metadata
	// TODO: Use once IaaS has extended the label regex to allow for forward slashes and dots
	// properties := map[string]string{driverClusterIDKey(): cs.Driver.clusterID}
	properties := map[string]string{}

	// see https://github.com/kubernetes-csi/external-snapshotter/pull/375/
	// Also, we don't want to tag every param, but we do honor the RecognizedCSISnapshotterParams
	for _, mKey := range sharedcsi.RecognizedCSISnapshotterParams {
		if v, ok := parameters[mKey]; ok {
			properties[mKey] = v
		}
	}

	payload := &iaas.CreateSnapshotPayload{
		Name:     new(name),
		VolumeId: volumeID,
	}
	if len(properties) > 0 {
		payload.Labels = stackitclient.LabelsFromTags(properties)
	}

	snap, err := cs.Instance.CreateSnapshot(ctx, *payload)
	if err != nil {
		klog.Errorf("Failed to Create snapshot: %v", err)
		return nil, status.Errorf(codes.Internal, "CreateSnapshot failed with error %v", err)
	}

	klog.V(3).Infof("CreateSnapshot %s from volume with ID: %s", name, volumeID)

	return snap, nil
}

func (cs *controllerServer) createBackup(ctx context.Context, cloud stackitclient.IaaSClient, name, volumeID string, snap *iaas.Snapshot, parameters map[string]string) (*iaas.Backup, error) { //nolint:lll // looks weird when shortened
	// Add cluster ID to the snapshot metadata
	// TODO: Use once IaaS has extended the label regex to allow for forward slashes and dots
	// properties := map[string]string{driverClusterIDKey(): cs.Driver.clusterID}
	properties := map[string]string{}

	// see https://github.com/kubernetes-csi/external-snapshotter/pull/375/
	// Also, we don't want to tag every param, but we do honor the RecognizedCSISnapshotterParams
	for _, mKey := range append(sharedcsi.RecognizedCSISnapshotterParams, stackitclient.SnapshotType) {
		if v, ok := parameters[mKey]; ok {
			properties[mKey] = v
		}
	}

	backup, err := cloud.CreateBackup(ctx, name, volumeID, *snap.Id, properties)
	if err != nil {
		klog.Errorf("Failed to Create backup: %v", err)
		return nil, status.Error(codes.Internal, fmt.Sprintf("CreateBackup failed with error %v", err))
	}
	klog.V(4).Infof("Backup created: %+v", backup)

	return backup, nil
}

func (cs *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	klog.V(4).Infof("DeleteSnapshot: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	id := req.GetSnapshotId()

	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "Snapshot ID must be provided in DeleteSnapshot request")
	}

	// If volumeSnapshot object was linked to a cinder backup, delete the backup.
	back, err := cloud.GetBackup(ctx, id)
	if err == nil && back != nil {
		err = cloud.DeleteBackup(ctx, id)
		if err != nil {
			klog.Errorf("Failed to Delete backup: %v", err)
			return nil, status.Error(codes.Internal, fmt.Sprintf("DeleteBackup failed with error %v", err))
		}
	}

	// Delegate the check to stackit itself
	err = cloud.DeleteSnapshot(ctx, id)
	if err != nil {
		if stackiterrors.IsNotFound(err) {
			klog.V(3).Infof("Snapshot %s is already deleted.", id)
			return &csi.DeleteSnapshotResponse{}, nil
		}
		klog.Errorf("Failed to Delete snapshot: %v", err)
		return nil, status.Errorf(codes.Internal, "DeleteSnapshot failed with error %v", err)
	}
	return &csi.DeleteSnapshotResponse{}, nil
}

func (cs *controllerServer) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	cloud := cs.Instance

	snapshotID := req.GetSnapshotId()
	if snapshotID != "" {
		snap, err := cloud.GetSnapshot(ctx, snapshotID)
		if err != nil {
			if !stackiterrors.IsNotFound(err) {
				return nil, status.Errorf(codes.Internal, "Failed to GetSnapshot %s: %v", snapshotID, err)
			}

			backup, backupErr := cloud.GetBackup(ctx, snapshotID)
			if backupErr != nil {
				if stackiterrors.IsNotFound(backupErr) {
					klog.V(3).Infof("Snapshot or backup %s not found", snapshotID)
					return &csi.ListSnapshotsResponse{}, nil
				}
				return nil, status.Errorf(codes.Internal, "Failed to GetBackup %s: %v", snapshotID, backupErr)
			}

			entry := backupSnapshotEntry(backup)
			return &csi.ListSnapshotsResponse{
				Entries: []*csi.ListSnapshotsResponse_Entry{entry},
			}, entry.Snapshot.CreationTime.CheckValid()
		}

		return &csi.ListSnapshotsResponse{
			Entries: []*csi.ListSnapshotsResponse_Entry{snapshotEntry(snap)},
		}, timestamppb.New(*snap.CreatedAt).CheckValid()
	}

	filters := map[string]string{
		"Status": stackitclient.SnapshotReadyStatus,
	}
	if req.GetSourceVolumeId() != "" {
		filters["VolumeID"] = req.GetSourceVolumeId()
	}

	snapshotList, _, err := cloud.ListSnapshots(ctx, filters)
	if err != nil {
		klog.Errorf("Failed to ListSnapshots: %v", err)
		return nil, status.Errorf(codes.Internal, "ListSnapshots failed with error %v", err)
	}

	backupList, err := cloud.ListBackups(ctx, filters)
	if err != nil {
		klog.Errorf("Failed to ListBackups: %v", err)
		return nil, status.Errorf(codes.Internal, "ListBackups failed with error %v", err)
	}

	entries := make([]*csi.ListSnapshotsResponse_Entry, 0, len(snapshotList)+len(backupList))
	for i := range snapshotList {
		entries = append(entries, snapshotEntry(&snapshotList[i]))
	}
	for i := range backupList {
		entries = append(entries, backupSnapshotEntry(&backupList[i]))
	}

	return &csi.ListSnapshotsResponse{
		Entries:   entries,
		NextToken: "",
	}, nil
}

func snapshotEntry(snapshot *iaas.Snapshot) *csi.ListSnapshotsResponse_Entry {
	ctime := timestamppb.New(*snapshot.CreatedAt)
	if err := ctime.CheckValid(); err != nil {
		klog.Errorf("Error to convert time to timestamp: %v", err)
	}

	return &csi.ListSnapshotsResponse_Entry{
		Snapshot: &csi.Snapshot{
			SizeBytes:      *snapshot.Size * util.GIBIBYTE,
			SnapshotId:     *snapshot.Id,
			SourceVolumeId: snapshot.VolumeId,
			CreationTime:   ctime,
			ReadyToUse:     true,
		},
	}
}

func backupSnapshotEntry(backup *iaas.Backup) *csi.ListSnapshotsResponse_Entry {
	ctime := timestamppb.New(*backup.CreatedAt)
	if err := ctime.CheckValid(); err != nil {
		klog.Errorf("Error to convert time to timestamp: %v", err)
	}

	return &csi.ListSnapshotsResponse_Entry{
		Snapshot: &csi.Snapshot{
			SizeBytes:      *backup.Size * util.GIBIBYTE,
			SnapshotId:     *backup.Id,
			SourceVolumeId: *backup.VolumeId,
			CreationTime:   ctime,
			ReadyToUse:     true,
		},
	}
}

// ControllerGetCapabilities implements the default GRPC callout.
// Default supports all capabilities
func (cs *controllerServer) ControllerGetCapabilities(_ context.Context, _ *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	klog.V(5).Infof("Using default ControllerGetCapabilities")

	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: cs.Driver.cscap,
	}, nil
}

func (cs *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) { //nolint:lll // looks weird when shortened
	cloud := cs.Instance

	reqVolCap := req.GetVolumeCapabilities()

	if len(reqVolCap) == 0 {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities Volume Capabilities must be provided")
	}
	volumeID := req.GetVolumeId()

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ValidateVolumeCapabilities Volume ID must be provided")
	}

	_, err := cloud.GetVolume(ctx, volumeID)
	if err != nil {
		if stackiterrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "ValidateVolumeCapabilities Volume %s not found", volumeID)
		}
		return nil, status.Errorf(codes.Internal, "ValidateVolumeCapabilities %v", err)
	}

	for _, volCap := range reqVolCap {
		if volCap.GetAccessMode().GetMode() != cs.Driver.vcap[0].Mode {
			return &csi.ValidateVolumeCapabilitiesResponse{Message: "Requested Volume Capability not supported"}, nil
		}
	}

	// Block Storage CSI driver currently supports one mode only
	resp := &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: []*csi.VolumeCapability{
				{
					AccessMode: cs.Driver.vcap[0],
				},
			},
		},
	}

	return resp, nil
}

func (cs *controllerServer) GetCapacity(_ context.Context, _ *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "GetCapacity is not yet implemented")
}

func (cs *controllerServer) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	klog.V(4).Infof("ControllerGetVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance
	volumeID := req.GetVolumeId()

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	var volume *iaas.Volume
	var err error
	volume, err = cloud.GetVolume(ctx, volumeID)
	if err != nil {
		if stackiterrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "Volume %s not found", volumeID)
		}
		return nil, status.Errorf(codes.Internal, "ControllerGetVolume failed with error %v", err)
	}

	ventry := csi.ControllerGetVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volumeID,
			CapacityBytes: *volume.Size * util.GIBIBYTE,
		},
	}

	volumeStatus := &csi.ControllerGetVolumeResponse_VolumeStatus{}
	volumeStatus.PublishedNodeIds = []string{*volume.ServerId}
	ventry.Status = volumeStatus

	return &ventry, nil
}

func (cs *controllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	klog.V(4).Infof("ControllerExpandVolume: called with args %+v", protosanitizer.StripSecrets(req))

	cloud := cs.Instance

	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	volCap := req.GetCapacityRange()
	if volCap == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity range not provided")
	}

	volSizeBytes := req.GetCapacityRange().GetRequiredBytes()
	volSizeGB := util.RoundUpSize(volSizeBytes, util.GIBIBYTE)
	maxVolSize := volCap.GetLimitBytes()

	if maxVolSize > 0 && maxVolSize < volSizeBytes {
		return nil, status.Error(codes.OutOfRange, "After round-up, volume size exceeds the limit specified")
	}

	volume, err := cloud.GetVolume(ctx, volumeID)
	if err != nil {
		if stackiterrors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, "Volume not found")
		}
		return nil, status.Errorf(codes.Internal, "GetVolume failed with error %v", err)
	}

	if volume.GetSize() >= volSizeGB {
		// a volume was already resized
		klog.V(2).Infof("Volume %q has been already expanded to %d, requested %d", volumeID, volume.GetSize(), volSizeGB)
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         volume.GetSize() * util.GIBIBYTE,
			NodeExpansionRequired: true,
		}, nil
	}

	err = cloud.ExpandVolume(ctx, volumeID, volume.GetStatus(), iaas.ResizeVolumePayload{Size: volSizeGB})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not resize volume %q to size %v: %v", volumeID, volSizeGB, err)
	}

	err = cloud.WaitVolumeResized(ctx, volumeID, volSizeGB)
	if err != nil {
		klog.Errorf("Failed to WaitVolumeResized of volume %s: %v", volumeID, err)
		return nil, status.Errorf(codes.Internal, "[ControllerExpandVolume] Volume %s not expanded to %d GiB: %v", volumeID, volSizeGB, err)
	}

	klog.V(4).Infof("ControllerExpandVolume resized volume %v to size %v", volumeID, volSizeGB)

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         volSizeBytes,
		NodeExpansionRequired: true,
	}, nil
}

func (cs *controllerServer) getCreateVolumeResponse(vol *iaas.Volume) *csi.CreateVolumeResponse {
	var volsrc *csi.VolumeContentSource
	var volumeSourceType stackitclient.VolumeSourceTypes
	volCnx := map[string]string{}

	if vol.Source != nil {
		volumeSourceType = stackitclient.VolumeSourceTypes(vol.Source.Type)
		switch volumeSourceType {
		case stackitclient.VolumeSource:
			volCnx[driverResizeRequiredKey()] = "true"

			volsrc = &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{
						VolumeId: vol.Source.Id,
					},
				},
			}
		case stackitclient.BackupSource:
			volCnx[driverResizeRequiredKey()] = "true"

			volsrc = &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: vol.Source.Id,
					},
				},
			}
		case stackitclient.SnapshotSource:
			volCnx[driverResizeRequiredKey()] = "true"

			volsrc = &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: vol.Source.Id,
					},
				},
			}
		}
	}

	accessibleTopology := []*csi.Topology{
		{
			Segments: map[string]string{activeTopologyKey(cs.Driver.legacyDriver): vol.AvailabilityZone},
		},
	}

	resp := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:           *vol.Id,
			CapacityBytes:      *vol.Size * util.GIBIBYTE,
			AccessibleTopology: accessibleTopology,
			ContentSource:      volsrc,
			VolumeContext:      volCnx,
		},
	}

	return resp
}

func createParameterConfig(parameters map[string]string) (stackitParameterConfig, error) {
	var config stackitParameterConfig
	err := mapstructure.Decode(parameters, &config)
	if err != nil {
		return stackitParameterConfig{}, err
	}
	return config, nil
}

func createVolumeEntries(vlist []iaas.Volume) []*csi.ListVolumesResponse_Entry {
	entries := make([]*csi.ListVolumesResponse_Entry, len(vlist))
	for i := range vlist {
		volume := &vlist[i]
		entries[i] = &csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{
				VolumeId:      *volume.Id,
				CapacityBytes: *volume.Size * util.GIBIBYTE,
			},
		}
		if volume.ServerId != nil {
			entries[i].Status = &csi.ListVolumesResponse_VolumeStatus{
				PublishedNodeIds: []string{*volume.ServerId},
			}
		}
	}
	return entries
}
