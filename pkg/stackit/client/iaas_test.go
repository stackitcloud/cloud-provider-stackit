package client

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	oapiError "github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/util/wait"

	mock "github.com/stackitcloud/cloud-provider-stackit/pkg/mock/iaas"
	"github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/stackiterrors"
)

var _ = Describe("Server", func() {
	var (
		mockCtrl       *gomock.Controller
		mockIaaSClient *mock.MockDefaultAPI
		client         *iaasClient
	)

	const (
		serverID = "server-uuid-123"
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockIaaSClient = mock.NewMockDefaultAPI(mockCtrl)

		client = &iaasClient{
			Client: mockIaaSClient,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("GetServer", func() {
		It("returns a server on success", func() {
			mockIaaSClient.EXPECT().
				GetServer(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetServerRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetServerExecute(gomock.Any()).Return(&iaas.Server{Id: new(serverID), Name: "my-server"}, nil)

			server, err := client.GetServer(context.Background(), "my-server")
			Expect(err).ToNot(HaveOccurred())
			Expect(*server.Id).To(Equal(serverID))
		})

		It("returns ErrorNotFound when API returns 404", func() {
			mockIaaSClient.EXPECT().
				GetServer(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetServerRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetServerExecute(gomock.Any()).Return(nil, &oapiError.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})

			_, err := client.GetServer(context.Background(), "my-server")
			Expect(err).To(HaveOccurred())
		})
	})

	Context("ListServers", func() {
		It("returns a list of servers with details", func() {
			mockItems := []iaas.Server{
				{Id: new("id-1"), Name: "server-1"},
			}

			mockIaaSClient.EXPECT().
				ListServers(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiListServersRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ListServersExecute(gomock.Any()).Return(&iaas.ServerListResponse{Items: mockItems}, nil)

			resp, err := client.ListServers(context.Background())
			Expect(err).ToNot(HaveOccurred())
			items := *resp
			Expect(items).To(HaveLen(1))
			Expect(*items[0].Id).To(Equal("id-1"))
		})
	})
})

var _ = Describe("Snapshot", func() {
	var (
		mockCtrl       *gomock.Controller
		mockIaaSClient *mock.MockDefaultAPI
		client         *iaasClient
	)

	const (
		snapshotID = "snapshot-uuid-123"
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockIaaSClient = mock.NewMockDefaultAPI(mockCtrl)

		client = &iaasClient{
			Client: mockIaaSClient,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("CreateSnapshot", func() {
		It("successfully creates a snapshot", func() {
			mockIaaSClient.EXPECT().
				CreateSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiCreateSnapshotRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().CreateSnapshotExecute(gomock.Any()).Return(&iaas.Snapshot{Id: new(snapshotID)}, nil)

			payload := iaas.CreateSnapshotPayload{Name: new("new-snapshot")}
			snapshot, err := client.CreateSnapshot(context.Background(), payload)
			Expect(err).ToNot(HaveOccurred())
			Expect(*snapshot.Id).To(Equal(snapshotID))
		})
	})

	Context("ListSnapshots", func() {
		It("returns a filtered list of snapshots", func() {
			mockItems := &iaas.SnapshotListResponse{
				Items: []iaas.Snapshot{
					{Id: new("id-1"), Name: new("snap-1")},
					{Id: new("id-2"), Name: new("snap-2")},
				},
			}

			mockIaaSClient.EXPECT().
				ListSnapshotsInProject(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiListSnapshotsInProjectRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ListSnapshotsInProjectExecute(gomock.Any()).Return(mockItems, nil)

			resp, _, err := client.ListSnapshots(context.Background(), nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp).To(HaveLen(2))
		})

		snapShotListResponse := iaas.SnapshotListResponse{
			Items: []iaas.Snapshot{
				{
					Id:       new("fake-snapshot"),
					Name:     new("fake-snapshot"),
					VolumeId: "some-special-volume",
					Status:   new("ERROR"),
				},
				{
					Id:       new("fake-snapshot2"),
					Name:     new("fake-snapshot2"),
					VolumeId: "some-special-volume",
					Status:   new("AVAILABLE"),
				},
				{
					Id:       new("wrong snapshot"),
					Name:     new("wrong snapshot"),
					VolumeId: "another-special-volume",
					Status:   new("AVAILABLE"),
				},
			},
		}

		DescribeTable("should return a filtered list of snapshots",
			func(filters map[string]string, expectedSnaps []iaas.Snapshot) {
				mockIaaSClient.EXPECT().ListSnapshotsInProject(gomock.Any(), gomock.Any(), gomock.Any()).Return(iaas.ApiListSnapshotsInProjectRequest{ApiService: mockIaaSClient})
				mockIaaSClient.EXPECT().ListSnapshotsInProjectExecute(gomock.Any()).Return(&snapShotListResponse, nil)

				snaps, _, err := client.ListSnapshots(context.Background(), filters)
				Expect(err).ToNot(HaveOccurred())
				Expect(snaps).To(Equal(expectedSnaps))
			},
			Entry("filter by VolumeID",
				map[string]string{"VolumeID": "some-special-volume"},
				[]iaas.Snapshot{
					{
						Id:       new("fake-snapshot"),
						Name:     new("fake-snapshot"),
						VolumeId: "some-special-volume",
						Status:   new("ERROR"),
					},
					{
						Id:       new("fake-snapshot2"),
						Name:     new("fake-snapshot2"),
						VolumeId: "some-special-volume",
						Status:   new("AVAILABLE"),
					},
				},
			),
			Entry("filter by name",
				map[string]string{"Name": "fake-snapshot"},
				[]iaas.Snapshot{
					{
						Id:       new("fake-snapshot"),
						Name:     new("fake-snapshot"),
						VolumeId: "some-special-volume",
						Status:   new("ERROR"),
					},
				},
			),
			Entry("filter by status and name",
				map[string]string{"Name": "fake-snapshot2", "Status": "AVAILABLE"},
				[]iaas.Snapshot{
					{
						Id:       new("fake-snapshot2"),
						Name:     new("fake-snapshot2"),
						VolumeId: "some-special-volume",
						Status:   new("AVAILABLE"),
					},
				},
			),
			Entry("no filters",
				map[string]string{},
				snapShotListResponse.Items,
			),
		)
	})

	Context("GetSnapshot", func() {
		It("returns a specific snapshot on success", func() {
			mockIaaSClient.EXPECT().
				GetSnapshot(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetSnapshotRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetSnapshotExecute(gomock.Any()).Return(&iaas.Snapshot{Id: new(snapshotID), Status: new("AVAILABLE")}, nil)

			snapshot, err := client.GetSnapshot(context.Background(), snapshotID)
			Expect(err).ToNot(HaveOccurred())
			Expect(*snapshot.Id).To(Equal(snapshotID))
		})
	})

	Context("DeleteSnapshot", func() {
		It("deletes the snapshot successfully", func() {
			mockIaaSClient.EXPECT().
				DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiDeleteSnapshotRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().DeleteSnapshotExecute(gomock.Any()).Return(nil)

			err := client.DeleteSnapshot(context.Background(), snapshotID)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("WaitSnapshotReady", func() {
		It("returns the current status of the snapshot", func() {
			mockIaaSClient.EXPECT().
				GetSnapshot(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetSnapshotRequest{ApiService: mockIaaSClient}).AnyTimes()
			mockIaaSClient.EXPECT().GetSnapshotExecute(gomock.Any()).Return(&iaas.Snapshot{Id: new(snapshotID), Status: new("AVAILABLE")}, nil).AnyTimes()

			status, err := client.WaitSnapshotReady(context.Background(), snapshotID)
			Expect(err).ToNot(HaveOccurred())
			Expect(*status).To(Equal("AVAILABLE"))
		})

		It("returns an error if the snapshot retrieval fails", func() {
			mockIaaSClient.EXPECT().
				GetSnapshot(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetSnapshotRequest{ApiService: mockIaaSClient}).AnyTimes()
			mockIaaSClient.EXPECT().GetSnapshotExecute(gomock.Any()).Return(nil, fmt.Errorf("api error")).AnyTimes()

			status, err := client.WaitSnapshotReady(context.Background(), snapshotID)
			Expect(err).To(HaveOccurred())
			Expect(status).ToNot(BeNil())
			Expect(*status).To(Equal("Failed to get Snapshot status"))
		})

		It("wraps the underlying context error on interruption", func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			mockIaaSClient.EXPECT().
				GetSnapshot(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetSnapshotRequest{ApiService: mockIaaSClient}).AnyTimes()
			mockIaaSClient.EXPECT().GetSnapshotExecute(gomock.Any()).Return(nil, fmt.Errorf("not called")).AnyTimes()

			_, err := client.WaitSnapshotReady(ctx, snapshotID)
			Expect(err).To(MatchError(context.Canceled))
		})
	})
})

var _ = Describe("Backup", func() {
	var (
		mockCtrl       *gomock.Controller
		mockIaaSClient *mock.MockDefaultAPI
		client         *iaasClient
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockIaaSClient = mock.NewMockDefaultAPI(mockCtrl)

		client = &iaasClient{
			Client: mockIaaSClient,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("buildCreateBackupPayload", func() {
		DescribeTable("successful payload variants",
			func(name, volID, snapshotID string, tags map[string]string, expectedPayload iaas.CreateBackupPayload) {
				actualPayload, err := BuildCreateBackupPayload(name, volID, snapshotID, tags)
				Expect(err).ToNot(HaveOccurred())
				Expect(actualPayload).To(Equal(expectedPayload))
			},
			Entry("with volume source and nil tags", "expected-name", "volume-id", "", nil, iaas.CreateBackupPayload{
				Name:        new("expected-name"),
				Description: new(BackupDescription),
				Source:      iaas.BackupSource{Type: "volume", Id: "volume-id"},
				Labels:      nil,
			}),
			Entry("with snapshot source and special characters in tags", "expected-name", "", "snapshot-id",
				map[string]string{
					"special": "tag with spaces and !@#$%^&*()",
					"normal":  "value",
				},
				iaas.CreateBackupPayload{
					Name:        new("expected-name"),
					Description: new(BackupDescription),
					Source:      iaas.BackupSource{Type: "snapshot", Id: "snapshot-id"},
					Labels: map[string]any{
						"special": "tag with spaces and !@#$%^&*()",
						"normal":  "value",
					},
				},
			),
			Entry("with empty tags map", "expected-name", "volume-id", "", map[string]string{}, iaas.CreateBackupPayload{
				Name:        new("expected-name"),
				Description: new(BackupDescription),
				Source:      iaas.BackupSource{Type: "volume", Id: "volume-id"},
				Labels:      map[string]any{},
			}),
			Entry("with long backup name", "very-long-backup-name-"+string(make([]byte, 200)), "volume-id", "", nil, iaas.CreateBackupPayload{
				Name:        new("very-long-backup-name-" + string(make([]byte, 200))),
				Description: new(BackupDescription),
				Source:      iaas.BackupSource{Type: "volume", Id: "volume-id"},
			}),
			Entry("when both volume and snapshot are provided snapshot wins", "expected-name", "volume-id", "snapshot-id", nil, iaas.CreateBackupPayload{
				Name:        new("expected-name"),
				Description: new(BackupDescription),
				Source:      iaas.BackupSource{Type: "snapshot", Id: "snapshot-id"},
			}),
		)

		DescribeTable("validation error variants",
			func(name, volID, snapshotID, expectedError string) {
				actualPayload, err := BuildCreateBackupPayload(name, volID, snapshotID, nil)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal(expectedError))
				Expect(actualPayload).To(Equal(iaas.CreateBackupPayload{}))
			},
			Entry("empty name", "", "volume-id", "", "backup name cannot be empty"),
			Entry("missing volume and snapshot IDs", "expected-name", "", "", "either volID or snapshotID must be provided"),
		)
	})

	Context("CreateBackup API Calls", func() {
		It("returns backup on successful API call", func() {
			mockIaaSClient.EXPECT().
				CreateBackup(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiCreateBackupRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().CreateBackupExecute(gomock.Any()).Return(&iaas.Backup{Id: new("expected-backup-id")}, nil)

			backup, err := client.CreateBackup(context.Background(), "expected-name", "volume-id", "", nil)

			Expect(err).ToNot(HaveOccurred())
			Expect(*backup.Id).To(Equal("expected-backup-id"))
		})

		It("returns error when API fails", func() {
			mockIaaSClient.EXPECT().
				CreateBackup(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiCreateBackupRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().CreateBackupExecute(gomock.Any()).Return(nil, fmt.Errorf("API error"))

			_, err := client.CreateBackup(context.Background(), "expected-name", "volume-id", "", nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("API error"))
		})

		DescribeTable("returns error when payload is invalid",
			func(name, volID, snapshotID, expectedError string) {
				mockIaaSClient.EXPECT().CreateBackup(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
				mockIaaSClient.EXPECT().CreateBackupExecute(gomock.Any()).Times(0)

				backup, err := client.CreateBackup(context.Background(), name, volID, snapshotID, nil)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Equal(expectedError))
				Expect(backup).To(BeNil())
			},
			Entry("empty name", "", "volume-id", "", "backup name cannot be empty"),
			Entry("missing volume and snapshot IDs", "expected-name", "", "", "either volID or snapshotID must be provided"),
		)
	})

	Context("ListBackups", func() {
		It("returns a filtered list of backups on success", func() {
			mockBackups := &iaas.BackupListResponse{
				Items: []iaas.Backup{
					{Id: new("id-1"), Name: new("backup-1")},
					{Id: new("id-2"), Name: new("backup-2")},
				},
			}

			mockIaaSClient.EXPECT().
				ListBackups(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiListBackupsRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ListBackupsExecute(gomock.Any()).Return(mockBackups, nil)

			backups, err := client.ListBackups(context.Background(), nil)

			Expect(err).ToNot(HaveOccurred())
			Expect(backups).To(HaveLen(2))
			Expect(*backups[0].Id).To(Equal("id-1"))
		})

		It("returns error when list API fails", func() {
			mockIaaSClient.EXPECT().
				ListBackups(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiListBackupsRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ListBackupsExecute(gomock.Any()).Return(nil, fmt.Errorf("execute error"))

			_, err := client.ListBackups(context.Background(), nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("GetBackup", func() {
		It("returns a specific backup", func() {
			mockIaaSClient.EXPECT().
				GetBackup(gomock.Any(), gomock.Any(), gomock.Any(), "backup-id").
				Return(iaas.ApiGetBackupRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetBackupExecute(gomock.Any()).Return(&iaas.Backup{Id: new("backup-id")}, nil)

			backup, err := client.GetBackup(context.Background(), "backup-id")
			Expect(err).ToNot(HaveOccurred())
			Expect(*backup.Id).To(Equal("backup-id"))
		})
	})

	Context("DeleteBackup", func() {
		It("calls delete successfully", func() {
			mockIaaSClient.EXPECT().
				DeleteBackup(gomock.Any(), gomock.Any(), gomock.Any(), "backup-id").
				Return(iaas.ApiDeleteBackupRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().DeleteBackupExecute(gomock.Any()).Return(nil)

			err := client.DeleteBackup(context.Background(), "backup-id")
			Expect(err).ToNot(HaveOccurred())
		})

		It("returns error if delete fails", func() {
			mockIaaSClient.EXPECT().
				DeleteBackup(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiDeleteBackupRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().DeleteBackupExecute(gomock.Any()).Return(fmt.Errorf("delete failed"))

			err := client.DeleteBackup(context.Background(), "any-id")
			Expect(err).To(HaveOccurred())
		})
	})

	Context("WaitBackupReady", func() {
		It("returns the backup status when it becomes ready", func() {
			mockIaaSClient.EXPECT().
				GetBackup(gomock.Any(), gomock.Any(), gomock.Any(), "backup-id").
				Return(iaas.ApiGetBackupRequest{ApiService: mockIaaSClient}).AnyTimes()
			mockIaaSClient.EXPECT().GetBackupExecute(gomock.Any()).Return(&iaas.Backup{Id: new("backup-id"), Status: new(BackupReadyStatus)}, nil).AnyTimes()

			status, err := client.WaitBackupReady(context.Background(), "backup-id", 1, 1)
			Expect(err).ToNot(HaveOccurred())
			Expect(*status).To(Equal(BackupReadyStatus))
		})

		It("returns error on timeout or wait failure", func() {
			mockIaaSClient.EXPECT().
				GetBackup(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetBackupRequest{ApiService: mockIaaSClient}).AnyTimes()
			mockIaaSClient.EXPECT().GetBackupExecute(gomock.Any()).Return(nil, fmt.Errorf("timeout waiting for backup")).AnyTimes()

			status, err := client.WaitBackupReady(context.Background(), "id", 1, 1)
			Expect(err).To(HaveOccurred())
			Expect(status).NotTo(BeNil())
		})
	})
})

var _ = Describe("Volume", func() {
	var (
		mockCtrl       *gomock.Controller
		mockIaaSClient *mock.MockDefaultAPI
		client         *iaasClient
	)

	const (
		projectID = "project-id"
		region    = "eu01"
		volumeID  = "vol-123"
		serverID  = "server-123"
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockIaaSClient = mock.NewMockDefaultAPI(mockCtrl)

		client = &iaasClient{
			Client: mockIaaSClient,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Context("Volume Lifecycle", func() {
		It("CreateVolume successfully calls the API", func() {
			mockIaaSClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiCreateVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().CreateVolumeExecute(gomock.Any()).Return(&iaas.Volume{Id: new(volumeID)}, nil)

			vol, err := client.CreateVolume(context.Background(), iaas.CreateVolumePayload{})
			Expect(err).ToNot(HaveOccurred())
			Expect(*vol.Id).To(Equal(volumeID))
		})

		It("GetVolume returns a specific volume", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).Return(&iaas.Volume{Id: new(volumeID), Name: new("test-vol")}, nil)

			vol, err := client.GetVolume(context.Background(), volumeID)
			Expect(err).ToNot(HaveOccurred())
			Expect(*vol.Name).To(Equal("test-vol"))
		})

		It("DeleteVolume fails if volume is still attached (diskIsUsed logic)", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).Return(&iaas.Volume{Id: new(volumeID), ServerId: new(serverID)}, nil)

			err := client.DeleteVolume(context.Background(), volumeID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("still attached"))
		})
	})

	Context("Attach/Detach Volume", func() {
		It("AttachVolume calls the API directly without any pre-checks", func() {
			mockIaaSClient.EXPECT().AddVolumeToServer(gomock.Any(), gomock.Any(), gomock.Any(), serverID, volumeID).
				Return(iaas.ApiAddVolumeToServerRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().AddVolumeToServerExecute(gomock.Any()).Return(
				&iaas.VolumeAttachment{VolumeId: new(volumeID), ServerId: new(serverID)}, nil)

			err := client.AttachVolume(context.Background(), serverID, volumeID, iaas.AddVolumeToServerPayload{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("DetachVolume calls the API directly without any pre-checks", func() {
			mockIaaSClient.EXPECT().RemoveVolumeFromServer(gomock.Any(), gomock.Any(), gomock.Any(), serverID, volumeID).
				Return(iaas.ApiRemoveVolumeFromServerRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().RemoveVolumeFromServerExecute(gomock.Any()).Return(nil)

			err := client.DetachVolume(context.Background(), serverID, volumeID)
			Expect(err).ToNot(HaveOccurred())
		})

		It("DetachVolume wraps the API error", func() {
			mockIaaSClient.EXPECT().RemoveVolumeFromServer(gomock.Any(), gomock.Any(), gomock.Any(), serverID, volumeID).
				Return(iaas.ApiRemoveVolumeFromServerRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().RemoveVolumeFromServerExecute(gomock.Any()).Return(fmt.Errorf("boom"))

			err := client.DetachVolume(context.Background(), serverID, volumeID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to detach volume"))
		})
	})

	Context("ExpandVolume", func() {
		It("successfully resizes an Available volume", func() {
			mockIaaSClient.EXPECT().
				ResizeVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiResizeVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ResizeVolumeExecute(gomock.Any()).Return(nil)

			err := client.ExpandVolume(context.Background(), volumeID, VolumeAvailableStatus, iaas.ResizeVolumePayload{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("successfully resizes a volume in retryable error state", func() {
			mockIaaSClient.EXPECT().
				ResizeVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiResizeVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().ResizeVolumeExecute(gomock.Any()).Return(nil)

			err := client.ExpandVolume(context.Background(), volumeID, VolumeRetryableKMSErrorStatus, iaas.ResizeVolumePayload{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("errors when volume is in a bad state for resize", func() {
			err := client.ExpandVolume(context.Background(), volumeID, "ERROR", iaas.ResizeVolumePayload{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be resized"))
		})
	})

	Context("Waiting Logic", func() {
		Describe("WaitVolumeResized", func() {
			expectVolume := func(status string, size int64) {
				mockIaaSClient.EXPECT().
					GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
				mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
					Return(&iaas.Volume{Id: new(volumeID), Status: new(status), Size: new(size)}, nil)
			}

			BeforeEach(func() {
				defaultBackoff := volumeResizeBackoff
				volumeResizeBackoff = wait.Backoff{Steps: 2}
				DeferCleanup(func() { volumeResizeBackoff = defaultBackoff })
			})

			DescribeTable("returns nil when the volume is usable and has at least the requested size",
				func(status string, size int64) {
					expectVolume(status, size)

					err := client.WaitVolumeResized(context.Background(), volumeID, 20)
					Expect(err).ToNot(HaveOccurred())
				},
				Entry("attached, exact size", VolumeAttachedStatus, int64(20)),
				Entry("available, larger size", VolumeAvailableStatus, int64(21)),
			)

			It("keeps polling while the volume is resizing", func() {
				expectVolume("RESIZING", 10)
				expectVolume(VolumeAvailableStatus, 20)

				err := client.WaitVolumeResized(context.Background(), volumeID, 20)
				Expect(err).ToNot(HaveOccurred())
			})

			It("returns an error with both sizes when the size is not reached", func() {
				expectVolume(VolumeAvailableStatus, 10)
				expectVolume(VolumeAvailableStatus, 10)

				err := client.WaitVolumeResized(context.Background(), volumeID, 20)
				Expect(err).To(MatchError(ContainSubstring("has size 10 GiB after resize, requested 20 GiB")))
			})

			It("fails fast when the volume is in an error state", func() {
				expectVolume("ERROR_RESIZING", 10)

				err := client.WaitVolumeResized(context.Background(), volumeID, 20)
				Expect(err).To(MatchError(ContainSubstring("ERROR_RESIZING")))
			})
		})

		It("WaitVolumeTargetStatusWithCustomBackoff returns the refreshed volume", func() {
			mockIaaSClient.EXPECT().
				GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			updatedVolume := &iaas.Volume{Id: new(volumeID), Status: new("available")}
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).Return(updatedVolume, nil)

			volume, err := client.WaitVolumeTargetStatusWithCustomBackoff(
				context.Background(), volumeID, []string{"available"}, wait.Backoff{Steps: 1},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(volume).To(BeIdenticalTo(updatedVolume))
		})

		Describe("WaitVolumeTargetStatusWithCustomBackoff polling and context handling", func() {
			expectVolumeStatus := func(status string) {
				mockIaaSClient.EXPECT().
					GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
				mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
					Return(&iaas.Volume{Id: new(volumeID), Status: new(status)}, nil)
			}

			testBackoff := wait.Backoff{
				Duration: 5 * time.Millisecond,
				Factor:   1.2,
				Steps:    10,
			}

			It("polls across multiple iterations until the target status is reached", func() {
				expectVolumeStatus(VolumeRestoringBackupStatus)
				expectVolumeStatus(VolumeRestoringBackupStatus)
				expectVolumeStatus(VolumeAvailableStatus)

				volume, err := client.WaitVolumeTargetStatusWithCustomBackoff(
					context.Background(), volumeID, []string{VolumeAvailableStatus}, testBackoff,
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(volume.GetStatus()).To(Equal(VolumeAvailableStatus))
			})

			It("fails fast when the volume enters an error state", func() {
				expectVolumeStatus(VolumeRestoringBackupStatus)
				expectVolumeStatus("ERROR_RESTORING-BACKUP")

				volume, err := client.WaitVolumeTargetStatusWithCustomBackoff(
					context.Background(), volumeID, []string{VolumeAvailableStatus}, testBackoff,
				)
				Expect(err).To(MatchError(ContainSubstring("ERROR_RESTORING-BACKUP")))
				Expect(volume.GetStatus()).To(Equal("ERROR_RESTORING-BACKUP"))
			})

			It("stops polling immediately when the context deadline is exceeded", func() {
				mockIaaSClient.EXPECT().
					GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient}).AnyTimes()
				mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
					Return(&iaas.Volume{Id: new(volumeID), Status: new(VolumeRestoringBackupStatus)}, nil).AnyTimes()

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()

				volume, err := client.WaitVolumeTargetStatusWithCustomBackoff(
					ctx, volumeID, []string{VolumeAvailableStatus}, testBackoff,
				)
				Expect(err).To(MatchError(context.DeadlineExceeded))
				Expect(volume.GetStatus()).To(Equal(VolumeRestoringBackupStatus))
			})

			It("stops polling immediately when the context is canceled", func() {
				ctx, cancel := context.WithCancel(context.Background())

				mockIaaSClient.EXPECT().
					GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
				mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
					DoAndReturn(func(_ iaas.ApiGetVolumeRequest) (*iaas.Volume, error) {
						cancel()
						return &iaas.Volume{Id: new(volumeID), Status: new(VolumeRestoringBackupStatus)}, nil
					})

				_, err := client.WaitVolumeTargetStatusWithCustomBackoff(
					ctx, volumeID, []string{VolumeAvailableStatus}, wait.Backoff{
						Duration: 10 * time.Second,
						Factor:   1.15,
						Steps:    22,
					},
				)
				Expect(err).To(MatchError(context.Canceled))
			})
		})

		It("WaitDiskAttached returns error on timeout", func() {
			mockIaaSClient.EXPECT().
				GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{
					ApiService: mockIaaSClient,
				})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).Return(nil, fmt.Errorf("timeout"))

			err := client.WaitDiskAttached(context.Background(), serverID, volumeID)
			Expect(err).To(HaveOccurred())
		})

		DescribeTable("WaitDiskAttached succeeds once the volume is attached and usable",
			func(status string) {
				mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
				mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
					Return(&iaas.Volume{Id: new(volumeID), ServerId: new(serverID), Status: new(status)}, nil)

				Expect(client.WaitDiskAttached(context.Background(), serverID, volumeID)).To(Succeed())
			},
			Entry("ATTACHED", VolumeAttachedStatus),
		)

		It("WaitDiskAttached fails fast when the volume is not found", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
				Return(nil, &oapiError.GenericOpenAPIError{StatusCode: http.StatusNotFound})

			err := client.WaitDiskAttached(context.Background(), serverID, volumeID)
			Expect(stackiterrors.IsNotFound(err)).To(BeTrue())
		})

		It("WaitDiskAttached fails fast when the volume is attached to another server", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
				Return(&iaas.Volume{Id: new(volumeID), ServerId: new("other-server"), Status: new(VolumeAttachedStatus)}, nil)

			err := client.WaitDiskAttached(context.Background(), serverID, volumeID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("attached to server other-server"))
		})

		It("WaitDiskAttached fails fast when the volume is in an error state", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
				Return(&iaas.Volume{Id: new(volumeID), ServerId: new(serverID), Status: new("ERROR")}, nil)

			err := client.WaitDiskAttached(context.Background(), serverID, volumeID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error state ERROR"))
		})

		It("WaitDiskAttached wraps the underlying context error on interruption", func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := client.WaitDiskAttached(ctx, serverID, volumeID)
			Expect(err).To(MatchError(context.Canceled))
		})

		It("WaitDiskDetached succeeds once the server association is cleared", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).
				Return(&iaas.Volume{Id: new(volumeID), ServerId: nil, Status: new(VolumeAvailableStatus)}, nil)

			Expect(client.WaitDiskDetached(context.Background(), serverID, volumeID)).To(Succeed())
		})

		It("WaitDiskDetached propagates a GetVolume error", func() {
			mockIaaSClient.EXPECT().GetVolume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(iaas.ApiGetVolumeRequest{ApiService: mockIaaSClient})
			mockIaaSClient.EXPECT().GetVolumeExecute(gomock.Any()).Return(nil, fmt.Errorf("boom"))

			err := client.WaitDiskDetached(context.Background(), serverID, volumeID)
			Expect(err).To(HaveOccurred())
		})

		It("WaitDiskDetached wraps the underlying context error on interruption", func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := client.WaitDiskDetached(ctx, serverID, volumeID)
			Expect(err).To(MatchError(context.Canceled))
		})
	})
})
