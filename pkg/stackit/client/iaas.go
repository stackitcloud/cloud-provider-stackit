package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/stackiterrors"
	sdkconfig "github.com/stackitcloud/stackit-sdk-go/core/config"
	iaasalpha "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2alpha1api"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	"k8s.io/apimachinery/pkg/util/wait"
)

type iaasClient struct {
	Client      iaas.DefaultAPI
	AlphaClient iaasalpha.DefaultAPI
	opts        Options
	projectID   string
	region      string
}

type IaaSClient interface {
	GetServer(ctx context.Context, serverID string) (*iaas.Server, error)
	GetServerWithDetails(ctx context.Context, serverID string) (*iaas.Server, error)
	ListServers(ctx context.Context) (*[]iaas.Server, error)

	CreateSnapshot(ctx context.Context, payload iaas.CreateSnapshotPayload) (*iaas.Snapshot, error)
	ListSnapshots(ctx context.Context, filters map[string]string) ([]iaas.Snapshot, string, error)
	DeleteSnapshot(ctx context.Context, snapshotID string) error
	GetSnapshot(ctx context.Context, snapshotID string) (*iaas.Snapshot, error)
	WaitSnapshotReady(ctx context.Context, snapshotID string) (*string, error)

	CreateBackup(ctx context.Context, name, volID, snapshotID string, tags map[string]string) (*iaas.Backup, error)
	ListBackups(ctx context.Context, filters map[string]string) ([]iaas.Backup, error)
	DeleteBackup(ctx context.Context, backupID string) error
	GetBackup(ctx context.Context, backupID string) (*iaas.Backup, error)
	WaitBackupReady(ctx context.Context, backupID string, snapshotSize int64, backupMaxDurationSecondsPerGB int) (*string, error)

	CreateVolume(ctx context.Context, payload iaas.CreateVolumePayload) (*iaas.Volume, error)
	DeleteVolume(ctx context.Context, volumeID string) error
	AttachVolume(ctx context.Context, serverID, volumeID string, payload iaas.AddVolumeToServerPayload) error
	DetachVolume(ctx context.Context, serverID, volumeID string) error
	GetVolume(ctx context.Context, volumeID string) (*iaas.Volume, error)
	GetVolumesByName(ctx context.Context, volName string) ([]iaas.Volume, error)
	ListVolumes(ctx context.Context, _ int, _ string) ([]iaas.Volume, string, error)
	ExpandVolume(ctx context.Context, volumeID, volumeStatus string, payload iaas.ResizeVolumePayload) error
	WaitVolumeResized(ctx context.Context, volumeID string, sizeGB int64) error
	WaitDiskAttached(ctx context.Context, instanceID, volumeID string) error
	WaitDiskDetached(ctx context.Context, instanceID, volumeID string) error
	WaitVolumeTargetStatusWithCustomBackoff(ctx context.Context, volumeID string, tStatus []string, backoff wait.Backoff) (*iaas.Volume, error)

	ListRoutes(ctx context.Context, routingTableID string, labels LabelMap) ([]iaas.Route, error)
	AddRoutes(ctx context.Context, routingTableID string, routes []iaas.Route) error
	DeleteRoute(ctx context.Context, routingTableID string, routeID string) error
}

const (
	VolumeAvailableStatus         = "AVAILABLE"
	VolumeAttachedStatus          = "ATTACHED"
	VolumeInUseStatus             = "IN_USE"
	VolumeCreatingStatus          = "CREATING"
	VolumeRestoringBackupStatus   = "RESTORING-BACKUP"
	VolumeDownloadingStatus       = "DOWNLOADING"
	VolumeErrorStatus             = "ERROR"
	VolumeRetryableKMSErrorStatus = "ERROR_KMS-ENCRYPTION-PARAMS"
	diskAttachInitDelay           = 1 * time.Second
	diskAttachFactor              = 1.2
	diskAttachSteps               = 15
	diskDetachInitDelay           = 1 * time.Second
	diskDetachFactor              = 1.2
	diskDetachSteps               = 13
	defaultVolumeWaitTimeout      = 10 * time.Minute
	VolumeDescription             = "Created by STACKIT CSI driver"
)

const (
	BackupDescription                    = "Created by STACKIT CSI driver"
	backupReadyStatus                    = "AVAILABLE"
	backupErrorStatus                    = "error"
	BackupMaxDurationSecondsPerGBDefault = 20
	BackupMaxDurationPerGB               = "backup-max-duration-seconds-per-gb"
	backupBaseDurationSeconds            = 30
	backupReadyCheckIntervalSeconds      = 7
)

const (
	SnapshotReadyStatus = "AVAILABLE"
	snapReadyDuration   = 1 * time.Second
	snapReadyFactor     = 1.2
	snapReadySteps      = 10

	SnapshotType = "type"
)

type VolumeSourceTypes string

const (
	VolumeSource   VolumeSourceTypes = "volume"
	SnapshotSource VolumeSourceTypes = "snapshot"
	BackupSource   VolumeSourceTypes = "backup"
)

var (
	volumeErrorStates          = []string{"ERROR", "ERROR_BACKING-UP", "ERROR_DELETING", "ERROR_RESIZING", "ERROR_RESTORING-BACKUP"}
	volumeRetryAbleErrorStates = []string{VolumeRetryableKMSErrorStatus}
	volumeProvisioningStates   = []string{VolumeCreatingStatus, VolumeRestoringBackupStatus, VolumeDownloadingStatus}
)

func IsVolumeInError(status string) bool {
	return slices.Contains(volumeErrorStates, status) || slices.Contains(volumeRetryAbleErrorStates, status)
}

func IsVolumeRetryAble(status string) bool {
	return slices.Contains(volumeRetryAbleErrorStates, status)
}

func IsVolumeProvisioning(status string) bool {
	return slices.Contains(volumeProvisioningStates, status)
}

var volumeResizedStatuses = []string{VolumeAvailableStatus, VolumeAttachedStatus}

var volumeResizeBackoff = wait.Backoff{
	Duration: 20 * time.Second,
	Factor:   1.28,
	Steps:    5,
}

type Options struct {
	useVPCRoutes bool
	vpcID        string
	areaID       string
	orgID        string
}

type Option func(o *Options)

func WithVPC(id string) Option {
	return func(o *Options) {
		o.vpcID = id
		o.useVPCRoutes = true
	}
}

func WithArea(orgID, areaID string) Option {
	return func(o *Options) {
		o.orgID = orgID
		o.areaID = areaID
	}
}

// volumeUsableStatuses are the volume statuses that mark an attachment as usable on the node.
var volumeUsableStatuses = []string{VolumeAttachedStatus, VolumeInUseStatus}

func NewIaaSClient(region, projectID string, sdkOptions []sdkconfig.ConfigurationOption, clientOpts ...Option) (IaaSClient, error) {
	apiClient, err := iaas.NewAPIClient(sdkOptions...)
	if err != nil {
		return nil, err
	}
	alphaAPIClient, err := iaasalpha.NewAPIClient(sdkOptions...)
	if err != nil {
		return nil, err
	}

	opts := Options{}
	for _, clientOpt := range clientOpts {
		clientOpt(&opts)
	}
	return &iaasClient{
		Client:      apiClient.DefaultAPI,
		AlphaClient: alphaAPIClient.DefaultAPI,
		opts:        opts,
		projectID:   projectID,
		region:      region,
	}, nil
}

func (i *iaasClient) GetServer(ctx context.Context, serverID string) (*iaas.Server, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Server, error) {
		return i.Client.GetServer(ctx, i.projectID, i.region, serverID).Execute()
	})
}

func (i *iaasClient) GetServerWithDetails(ctx context.Context, serverID string) (*iaas.Server, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Server, error) {
		return i.Client.GetServer(ctx, i.projectID, i.region, serverID).Details(true).Execute()
	})
}

func (i *iaasClient) ListServers(ctx context.Context) (*[]iaas.Server, error) {
	return execute(ctx, func(ctx context.Context) (*[]iaas.Server, error) {
		resp, err := i.Client.ListServers(ctx, i.projectID, i.region).Details(true).Execute()
		if err != nil {
			return nil, err
		}

		return &resp.Items, nil
	})
}

//nolint:gocritic // Payload is passed by value to match the shared IaaSClient interface.
func (i *iaasClient) CreateSnapshot(ctx context.Context, payload iaas.CreateSnapshotPayload) (*iaas.Snapshot, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Snapshot, error) {
		return i.Client.
			CreateSnapshot(ctx, i.projectID, i.region).
			CreateSnapshotPayload(payload).
			Execute()
	})
}

func (i *iaasClient) ListSnapshots(ctx context.Context, filters map[string]string) ([]iaas.Snapshot, string, error) {
	resp, err := execute(ctx, func(ctx context.Context) (*iaas.SnapshotListResponse, error) {
		return i.Client.ListSnapshotsInProject(ctx, i.projectID, i.region).Execute()
	})
	if err != nil {
		return nil, "", err
	}

	filteredSnapshots := FilterSnapshots(resp.Items, filters)

	return filteredSnapshots, "", nil
}

func (i *iaasClient) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		return nil, i.Client.DeleteSnapshot(ctx, i.projectID, i.region, snapshotID).Execute()
	})
	return err
}

func (i *iaasClient) GetSnapshot(ctx context.Context, snapshotID string) (*iaas.Snapshot, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Snapshot, error) {
		return i.Client.GetSnapshot(ctx, i.projectID, i.region, snapshotID).Execute()
	})
}

func (i *iaasClient) WaitSnapshotReady(ctx context.Context, snapshotID string) (*string, error) {
	backoff := wait.Backoff{
		Duration: snapReadyDuration,
		Factor:   snapReadyFactor,
		Steps:    snapReadySteps,
	}

	err := wait.ExponentialBackoff(backoff, func() (bool, error) {
		ready, err := i.snapshotIsReady(ctx, snapshotID)
		if err != nil {
			return false, err
		}

		return ready, nil
	})

	if wait.Interrupted(err) {
		err = fmt.Errorf("timeout, Snapshot %s is still not Ready %v", snapshotID, err)
	}

	snap, _ := i.GetSnapshot(ctx, snapshotID)

	if snap != nil {
		return snap.Status, err
	}

	return new("Failed to get Snapshot status"), err
}

func (i *iaasClient) snapshotIsReady(ctx context.Context, snapshotID string) (bool, error) {
	snapshot, err := execute(ctx, func(ctx context.Context) (*iaas.Snapshot, error) {
		return i.Client.GetSnapshot(ctx, i.projectID, i.region, snapshotID).Execute()
	})
	if err != nil {
		return false, err
	}

	return *snapshot.Status == SnapshotReadyStatus, nil
}

func (i *iaasClient) CreateBackup(ctx context.Context, name, volID, snapshotID string, tags map[string]string) (*iaas.Backup, error) {
	payload, err := BuildCreateBackupPayload(name, volID, snapshotID, tags)
	if err != nil {
		return nil, err
	}

	return execute(ctx, func(ctx context.Context) (*iaas.Backup, error) {
		return i.Client.
			CreateBackup(ctx, i.projectID, i.region).
			CreateBackupPayload(payload).
			Execute()
	})
}

func BuildCreateBackupPayload(name, volID, snapshotID string, tags map[string]string) (iaas.CreateBackupPayload, error) {
	if name == "" {
		return iaas.CreateBackupPayload{}, errors.New("backup name cannot be empty")
	}

	if volID == "" && snapshotID == "" {
		return iaas.CreateBackupPayload{}, errors.New("either volID or snapshotID must be provided")
	}

	var backupSource VolumeSourceTypes
	var backupSourceID string
	if volID != "" {
		backupSource = VolumeSource
		backupSourceID = volID
	}
	if snapshotID != "" {
		backupSource = SnapshotSource
		backupSourceID = snapshotID
	}

	opts := iaas.CreateBackupPayload{
		Name:        new(name),
		Description: new(BackupDescription),
		Source: iaas.BackupSource{
			Type: string(backupSource),
			Id:   backupSourceID,
		},
	}
	if tags != nil {
		opts.Labels = LabelsFromTags(tags)
	}

	return opts, nil
}

func (i *iaasClient) ListBackups(ctx context.Context, filters map[string]string) ([]iaas.Backup, error) {
	resp, err := execute(ctx, func(ctx context.Context) (*iaas.BackupListResponse, error) {
		return i.Client.ListBackups(ctx, i.projectID, i.region).Execute()
	})
	if err != nil {
		return nil, err
	}

	filteredBackups := FilterBackups(resp.Items, filters)

	return filteredBackups, nil
}

func (i *iaasClient) DeleteBackup(ctx context.Context, backupID string) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		return nil, i.Client.DeleteBackup(ctx, i.projectID, i.region, backupID).Execute()
	})
	return err
}

func (i *iaasClient) GetBackup(ctx context.Context, backupID string) (*iaas.Backup, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Backup, error) {
		return i.Client.GetBackup(ctx, i.projectID, i.region, backupID).Execute()
	})
}

func (i *iaasClient) WaitBackupReady(ctx context.Context, backupID string, snapshotSize int64, backupMaxDurationSecondsPerGB int) (*string, error) {
	duration := time.Duration(int64(backupMaxDurationSecondsPerGB)*snapshotSize + backupBaseDurationSeconds)
	err := i.waitBackupReadyWithContext(backupID, duration)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("timeout, Backup %s is still not Ready: %w", backupID, err)
	}

	backup, _ := i.GetBackup(ctx, backupID)
	if backup != nil {
		return backup.Status, err
	}

	return new("Failed to get backup status"), err
}

func (i *iaasClient) waitBackupReadyWithContext(backupID string, duration time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), duration*time.Second)
	defer cancel()
	var done bool
	var err error
	ticker := time.NewTicker(backupReadyCheckIntervalSeconds * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			done, err = i.backupIsReady(ctx, backupID)
			if err != nil {
				return err
			}

			if done {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Supporting function for waitBackupReadyWithContext().
// Returns true when the backup is ready.
func (i *iaasClient) backupIsReady(ctx context.Context, backupID string) (bool, error) {
	backup, err := i.GetBackup(ctx, backupID)
	if err != nil {
		return false, err
	}

	if *backup.Status == backupErrorStatus {
		return false, errors.New("backup is in error state")
	}

	return *backup.Status == backupReadyStatus, nil
}

//nolint:gocritic // Payload is passed by value to match the shared IaaSClient interface.
func (i *iaasClient) CreateVolume(ctx context.Context, payload iaas.CreateVolumePayload) (*iaas.Volume, error) {
	payload.Description = new(VolumeDescription)

	return execute(ctx, func(ctx context.Context) (*iaas.Volume, error) {
		return i.Client.CreateVolume(ctx, i.projectID, i.region).CreateVolumePayload(payload).Execute()
	})
}

func (i *iaasClient) DeleteVolume(ctx context.Context, volumeID string) error {
	used, err := i.diskIsUsed(ctx, volumeID)
	if err != nil {
		return err
	}
	if used {
		return fmt.Errorf("cannot delete the volume %q, it's still attached to a node", volumeID)
	}

	_, err = execute(ctx, func(ctx context.Context) (any, error) {
		return nil, i.Client.DeleteVolume(ctx, i.projectID, i.region, volumeID).Execute()
	})
	return err
}

// AttachVolume attaches a volume to a server. It performs no pre-checks: IaaS
// validates the request and returns the corresponding error from the create API.
func (i *iaasClient) AttachVolume(ctx context.Context, serverID, volumeID string, payload iaas.AddVolumeToServerPayload) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		return i.Client.
			AddVolumeToServer(ctx, i.projectID, i.region, serverID, volumeID).
			AddVolumeToServerPayload(payload).
			Execute()
	})
	return err
}

func (i *iaasClient) GetVolume(ctx context.Context, volumeID string) (*iaas.Volume, error) {
	return execute(ctx, func(ctx context.Context) (*iaas.Volume, error) {
		return i.Client.GetVolume(ctx, i.projectID, i.region, volumeID).Execute()
	})
}

func (i *iaasClient) GetVolumesByName(ctx context.Context, volName string) ([]iaas.Volume, error) {
	resp, err := execute(ctx, func(ctx context.Context) (*iaas.VolumeListResponse, error) {
		return i.Client.ListVolumes(ctx, i.projectID, i.region).Execute()
	})
	if err != nil {
		return nil, err
	}

	filterMap := map[string]string{"Name": volName}
	filteredVolumes := FilterVolumes(resp.Items, filterMap)

	return filteredVolumes, nil
}

func (i *iaasClient) ListVolumes(ctx context.Context, _ int, _ string) ([]iaas.Volume, string, error) {
	// TODO: Add support for pagination when IaaS adds it
	resp, err := execute(ctx, func(ctx context.Context) (*iaas.VolumeListResponse, error) {
		return i.Client.ListVolumes(ctx, i.projectID, i.region).Execute()
	})
	if err != nil {
		return nil, "", err
	}

	return resp.Items, "", nil
}

func (i *iaasClient) ExpandVolume(ctx context.Context, volumeID, volumeStatus string, payload iaas.ResizeVolumePayload) error {
	switch {
	case volumeStatus == VolumeAttachedStatus, volumeStatus == VolumeAvailableStatus, IsVolumeRetryAble(volumeStatus):
		_, err := execute(ctx, func(ctx context.Context) (any, error) {
			return nil, i.Client.
				ResizeVolume(ctx, i.projectID, i.region, volumeID).
				ResizeVolumePayload(payload).
				Execute()
		})
		return err

	default:
		return fmt.Errorf("volume cannot be resized, when status is %s", volumeStatus)
	}
}

// WaitVolumeResized waits until the volume is AVAILABLE or ATTACHED and has a size of at least sizeGB.
// ResizeVolume is asynchronous: when the storage backend rejects a resize, the volume returns to
// AVAILABLE or ATTACHED with its old size. WaitVolumeResized then returns an error after the backoff
// ends, so the caller does not report the resize as successful.
func (i *iaasClient) WaitVolumeResized(ctx context.Context, volumeID string, sizeGB int64) error {
	resized := func(v *iaas.Volume) bool {
		return slices.Contains(volumeResizedStatuses, v.GetStatus()) && v.GetSize() >= sizeGB
	}
	volume, err := i.waitVolume(ctx, volumeID, volumeResizeBackoff, resized)
	if wait.Interrupted(err) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("volume %s has size %d GiB after resize, requested %d GiB: the storage backend probably rejected the resize", volumeID, volume.GetSize(), sizeGB)
	}
	return err
}

func (i *iaasClient) WaitVolumeTargetStatusWithCustomBackoff(ctx context.Context, volumeID string, tStatus []string, backoff wait.Backoff) (*iaas.Volume, error) {
	inTargetStatus := func(v *iaas.Volume) bool {
		return slices.Contains(tStatus, v.GetStatus())
	}
	volume, err := i.waitVolume(ctx, volumeID, backoff, inTargetStatus)
	if wait.Interrupted(err) {
		err = fmt.Errorf("timeout on waiting for volume %s status to be in %v: %w", volumeID, tStatus, err)
	}
	return volume, err
}

// waitVolume polls GetVolume until done returns true, the volume enters an error state, or
// ctx/backoff stops it. ExponentialBackoffWithContext exits immediately when Cap sets
// Steps to 0, so capped/stepless waits use DelayFunc().Until to keep polling at Cap until
// ctx expires, while fixed-step waits (such as WaitVolumeResized) stay bounded by Steps.
func (i *iaasClient) waitVolume(ctx context.Context, volumeID string, backoff wait.Backoff, done func(*iaas.Volume) bool) (*iaas.Volume, error) {
	var lastVolume *iaas.Volume
	condition := func(ctx context.Context) (bool, error) {
		volume, err := i.GetVolume(ctx, volumeID)
		if err != nil {
			return false, err
		}
		lastVolume = volume
		if done(volume) {
			return true, nil
		}
		if IsVolumeInError(volume.GetStatus()) {
			return false, fmt.Errorf("volume is in Error State : %s", volume.GetStatus())
		}
		return false, nil
	}

	if backoff.Cap > 0 || backoff.Steps <= 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, defaultVolumeWaitTimeout)
			defer cancel()
		}
		if backoff.Duration <= 0 {
			backoff.Duration = time.Second
		}
		err := backoff.DelayFunc().Until(ctx, true, true, condition)
		return lastVolume, err
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, condition)
	return lastVolume, err
}

func (i *iaasClient) WaitDiskAttached(ctx context.Context, instanceID, volumeID string) error {
	backoff := wait.Backoff{
		Duration: diskAttachInitDelay,
		Factor:   diskAttachFactor,
		Steps:    diskAttachSteps,
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		volume, err := i.GetVolume(ctx, volumeID)
		if err != nil {
			// A volume deleted during the sleep phase must not abort the loop as a
			// hard error; ignore the not-found and keep polling until the timeout.
			return false, stackiterrors.IgnoreNotFound(err)
		}
		if serverID := volume.GetServerId(); serverID != "" && serverID != instanceID {
			return false, fmt.Errorf("volume %s is attached to server %s, not %s", volumeID, serverID, instanceID)
		}
		if IsVolumeInError(volume.GetStatus()) {
			return false, fmt.Errorf("volume %s is in error state %s", volumeID, volume.GetStatus())
		}
		return volume.GetServerId() == instanceID && slices.Contains(volumeUsableStatuses, volume.GetStatus()), nil
	})

	if wait.Interrupted(err) {
		err = fmt.Errorf("volume %q failed to be attached within the allowed time", volumeID)
	}

	return err
}

func (i *iaasClient) WaitDiskDetached(ctx context.Context, instanceID, volumeID string) error {
	backoff := wait.Backoff{
		Duration: diskDetachInitDelay,
		Factor:   diskDetachFactor,
		Steps:    diskDetachSteps,
	}

	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		volume, err := i.GetVolume(ctx, volumeID)
		if err != nil {
			return false, err
		}
		return volume.GetServerId() != instanceID, nil
	})

	if wait.Interrupted(err) {
		err = fmt.Errorf("volume %q failed to detach within the allowed time", volumeID)
	}

	return err
}

// DetachVolume detaches a volume from a server. It performs no pre-checks: IaaS
// handles the state validation and returns not-found when the attachment is gone.
func (i *iaasClient) DetachVolume(ctx context.Context, serverID, volumeID string) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		err := i.Client.RemoveVolumeFromServer(ctx, i.projectID, i.region, serverID, volumeID).Execute()
		if err != nil {
			return nil, fmt.Errorf("failed to detach volume %s from compute %s : %w", volumeID, serverID, err)
		}
		return nil, nil
	})
	return err
}

// diskIsUsed returns true whether a disk is attached to any node
func (i *iaasClient) diskIsUsed(ctx context.Context, volumeID string) (bool, error) {
	volume, err := i.GetVolume(ctx, volumeID)
	if err != nil {
		return false, err
	}

	diskUsed := volume.ServerId != nil && *volume.ServerId != ""

	return diskUsed, nil
}

func (i *iaasClient) ListRoutes(ctx context.Context, routingTableID string, labels LabelMap) ([]iaas.Route, error) {
	return execute(ctx, func(ctx context.Context) ([]iaas.Route, error) {
		return i.listRoutes(ctx, routingTableID, labels)
	})
}

func (i *iaasClient) listRoutes(ctx context.Context, routingTableID string, labels LabelMap) ([]iaas.Route, error) {
	if i.opts.useVPCRoutes {
		resp, err := i.AlphaClient.ListVPCStaticRoutes(ctx, i.projectID, i.opts.vpcID, i.region, routingTableID).
			LabelSelector(labels.Selector()).
			Execute()
		if err != nil {
			return nil, err
		}
		return toIaasRoutes(resp.GetItems()), nil
	}
	resp, err := i.Client.ListRoutesOfRoutingTable(ctx, i.opts.orgID, i.opts.areaID, i.region, routingTableID).
		LabelSelector(labels.Selector()).
		Execute()
	if err != nil {
		return nil, err
	}
	return resp.GetItems(), nil
}

func toIaasRoutes(routes []iaasalpha.Route) []iaas.Route {
	iaasRoutes := make([]iaas.Route, 0, len(routes))
	for _, r := range routes {
		destination := iaas.RouteDestination{}
		if r.Destination.DestinationCIDRv4 != nil {
			destination.DestinationCIDRv4 = &iaas.DestinationCIDRv4{
				Type:  iaas.DestinationCIDRv4Type(r.Destination.DestinationCIDRv4.Type),
				Value: r.Destination.DestinationCIDRv4.Value,
			}
		}
		if r.Destination.DestinationCIDRv6 != nil {
			destination.DestinationCIDRv6 = &iaas.DestinationCIDRv6{
				Type:  iaas.DestinationCIDRv6Type(r.Destination.DestinationCIDRv6.Type),
				Value: r.Destination.DestinationCIDRv6.Value,
			}
		}
		nextHop := iaas.RouteNexthop{}
		if r.Nexthop.NexthopBlackhole != nil {
			nextHop.NexthopBlackhole = &iaas.NexthopBlackhole{
				Type: iaas.NexthopBlackholeType(r.Nexthop.NexthopBlackhole.Type),
			}
		}
		if r.Nexthop.NexthopIPv4 != nil {
			nextHop.NexthopIPv4 = &iaas.NexthopIPv4{
				Type:  iaas.NexthopIPv4Type(r.Nexthop.NexthopIPv4.Type),
				Value: r.Nexthop.NexthopIPv4.Value,
			}
		}
		if r.Nexthop.NexthopIPv6 != nil {
			nextHop.NexthopIPv6 = &iaas.NexthopIPv6{
				Type:  iaas.NexthopIPv6Type(r.Nexthop.NexthopIPv6.Type),
				Value: r.Nexthop.NexthopIPv6.Value,
			}
		}
		if r.Nexthop.NexthopInternet != nil {
			nextHop.NexthopInternet = &iaas.NexthopInternet{
				Type: iaas.NexthopInternetType(r.Nexthop.NexthopInternet.Type),
			}
		}
		iaasRoutes = append(iaasRoutes, iaas.Route{
			CreatedAt:   r.CreatedAt,
			Destination: destination,
			Id:          r.Id,
			Labels:      r.Labels,
			Nexthop:     nextHop,
			UpdatedAt:   r.UpdatedAt,
		})
	}
	return iaasRoutes
}

func (i *iaasClient) AddRoutes(ctx context.Context, routingTableID string, routes []iaas.Route) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		err := i.addRoutes(ctx, routingTableID, routes)
		return nil, err
	})
	return err
}

func (i *iaasClient) addRoutes(ctx context.Context, routingTableID string, routes []iaas.Route) error {
	if i.opts.useVPCRoutes {
		var errs error
		for _, r := range routes {
			alphaRoute := toAlphaRoute(&r)
			payload := iaasalpha.AddVPCStaticRoutePayload{
				Destination: iaasalpha.AddVPCStaticRoutePayloadDestination(alphaRoute.Destination),
				Labels:      alphaRoute.Labels,
				Nexthop:     iaasalpha.AddVPCStaticRoutePayloadNexthop(alphaRoute.Nexthop),
			}
			_, err := i.AlphaClient.AddVPCStaticRoute(ctx, i.projectID, i.opts.vpcID, i.region, routingTableID).
				AddVPCStaticRoutePayload(payload).
				Execute()
			if err != nil {
				errs = errors.Join(errs, err)
			}
		}
		return errs
	}

	payload := iaas.NewAddRoutesToRoutingTablePayload(routes)
	_, err := i.Client.AddRoutesToRoutingTable(ctx, i.opts.orgID, i.opts.areaID, i.region, routingTableID).
		AddRoutesToRoutingTablePayload(*payload).
		Execute()
	return err
}

func toAlphaRoute(r *iaas.Route) iaasalpha.Route {
	destination := iaasalpha.RouteDestination{}
	if r.Destination.DestinationCIDRv4 != nil {
		destination.DestinationCIDRv4 = &iaasalpha.DestinationCIDRv4{
			Type:  string(r.Destination.DestinationCIDRv4.Type),
			Value: r.Destination.DestinationCIDRv4.Value,
		}
	}
	if r.Destination.DestinationCIDRv6 != nil {
		destination.DestinationCIDRv6 = &iaasalpha.DestinationCIDRv6{
			Type:  string(r.Destination.DestinationCIDRv6.Type),
			Value: r.Destination.DestinationCIDRv6.Value,
		}
	}
	nextHop := iaasalpha.RouteNexthop{}
	if r.Nexthop.NexthopBlackhole != nil {
		nextHop.NexthopBlackhole = &iaasalpha.NexthopBlackhole{
			Type: string(r.Nexthop.NexthopBlackhole.Type),
		}
	}
	if r.Nexthop.NexthopIPv4 != nil {
		nextHop.NexthopIPv4 = &iaasalpha.NexthopIPv4{
			Type:  string(r.Nexthop.NexthopIPv4.Type),
			Value: r.Nexthop.NexthopIPv4.Value,
		}
	}
	if r.Nexthop.NexthopIPv6 != nil {
		nextHop.NexthopIPv6 = &iaasalpha.NexthopIPv6{
			Type:  string(r.Nexthop.NexthopIPv6.Type),
			Value: r.Nexthop.NexthopIPv6.Value,
		}
	}
	if r.Nexthop.NexthopInternet != nil {
		nextHop.NexthopInternet = &iaasalpha.NexthopInternet{
			Type: string(r.Nexthop.NexthopInternet.Type),
		}
	}
	return iaasalpha.Route{
		CreatedAt:   r.CreatedAt,
		Destination: destination,
		Id:          r.Id,
		Labels:      r.Labels,
		Nexthop:     nextHop,
		UpdatedAt:   r.UpdatedAt,
	}
}

func (i *iaasClient) DeleteRoute(ctx context.Context, routingTableID, routeID string) error {
	_, err := execute(ctx, func(ctx context.Context) (any, error) {
		return nil, i.deleteRoute(ctx, routingTableID, routeID)
	})
	return err
}

func (i *iaasClient) deleteRoute(ctx context.Context, routingTableID, routeID string) error {
	if i.opts.useVPCRoutes {
		return i.AlphaClient.DeleteVPCStaticRoute(ctx, i.projectID, i.opts.vpcID, i.region, routingTableID, routeID).Execute()
	}
	return i.Client.DeleteRouteFromRoutingTable(ctx, i.opts.orgID, i.opts.areaID, i.region, routingTableID, routeID).Execute()
}
