package blockstorage

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	sharedcsi "github.com/stackitcloud/cloud-provider-stackit/pkg/csi"
	"github.com/stackitcloud/cloud-provider-stackit/pkg/csi/util"
	stackitclient "github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/client"
	stackitclientmock "github.com/stackitcloud/cloud-provider-stackit/pkg/stackit/client/mock"
	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ = Describe("ControllerServer test", Ordered, func() {
	var (
		fakeCs       *controllerServer
		iaasClient   *stackitclientmock.MockIaaSClient
		FakeEndpoint = "tcp://127.0.0.1:10000"
		FakeCluster  = "cluster"
		stdCapRange  = &csi.CapacityRange{
			RequiredBytes: util.GIBIBYTE * 20,
		}
		stdSnapParams = map[string]string{
			"type": "snapshot",
		}
		stdVolCap = &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		}
		stdVolCaps = []*csi.VolumeCapability{
			stdVolCap,
		}
	)

	BeforeEach(func() {
		d := NewDriver(&DriverOpts{Endpoint: FakeEndpoint, ClusterID: FakeCluster})

		mockCtrl := gomock.NewController(GinkgoT())
		iaasClient = stackitclientmock.NewMockIaaSClient(mockCtrl)

		fakeCs = NewControllerServer(d, iaasClient)
	})

	Describe("CreateVolume", func() {
		It("should create a volume with minimal information", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)

			vol := &iaas.Volume{
				Id:               new("volume-id"),
				Name:             new("new volume"),
				AvailabilityZone: "eu01",
				Size:             new(int64(20)),
			}

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(vol, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).Return(vol, nil)

			resp, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp).NotTo(BeNil())
			Expect(resp.Volume.VolumeId).To(Equal("volume-id"))
			Expect(resp.Volume.CapacityBytes).To(Equal(util.GIBIBYTE * 20))
		})

		It("should set encryption parameters for a fresh encrypted volume", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "encrypted volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
				Parameters: map[string]string{
					"encrypted":         "true",
					"type":              "perf1",
					"kmsServiceAccount": "sa",
					"kmsKeyID":          "kid",
					"kmsKeyringID":      "krid",
					"kmsKeyVersion":     "1",
				},
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "encrypted volume").Return([]iaas.Volume{}, nil)

			var captured iaas.CreateVolumePayload
			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, payload iaas.CreateVolumePayload) (*iaas.Volume, error) {
					captured = payload
					return &iaas.Volume{Id: new("volume-id"), Size: new(int64(20))}, nil
				})
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), "volume-id", gomock.Any(), gomock.Any()).Return(nil, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
			Expect(captured.Source).To(BeNil())
			Expect(captured.EncryptionParameters).ToNot(BeNil())
			Expect(captured.EncryptionParameters.KekKeyId).To(Equal("kid"))
		})

		It("should not accept an empty volume name", func() {
			req := &csi.CreateVolumeRequest{
				Name: "",
			}

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
			Expect(err.Error()).To(ContainSubstring("missing Volume Name"))
		})

		It("should not accept empty volume capabilities", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "volume name",
				VolumeCapabilities: nil,
			}

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
			Expect(err.Error()).To(ContainSubstring("missing Volume capability"))
		})

		It("should prefer the availability zone defined in VolumeParameters", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "volume name",
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					"type":         "perf1",
					"availability": "zone-from-parameters",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{Segments: map[string]string{activeTopologyKey(false): "zone-from-accessibility-reqs"}},
					},
				},
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "volume name").Return([]iaas.Volume{}, nil)

			vol := &iaas.Volume{
				Id:               new("volume-id"),
				Name:             new("volume name"),
				AvailabilityZone: "zone-from-parameters",
				Size:             new(int64(20)),
			}

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(vol, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).Return(vol, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should use the availability zone defined in AccessibilityRequirements as fallback", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "volume name",
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					"type": "perf1",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{Segments: map[string]string{activeTopologyKey(false): "zone-from-accessibility-reqs"}},
					},
				},
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "volume name").Return([]iaas.Volume{}, nil)

			vol := &iaas.Volume{
				Id:               new("volume-id"),
				Name:             new("volume name"),
				AvailabilityZone: "zone-from-accessibility-reqs",
				Size:             new(int64(20)),
			}

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(vol, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).Return(vol, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail when looking for existing volumes fails", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return(nil, fmt.Errorf("injected error"))

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("injected error"))
		})

		It("should use an existing volume if it fits the requirements", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-available-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(stackitclient.VolumeAvailableStatus),
					AvailabilityZone: "eu01",
				},
			}, nil)

			resp, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp).NotTo(BeNil())
			Expect(resp.Volume.VolumeId).To(Equal("existing-available-volume-id"))
			Expect(resp.Volume.CapacityBytes).To(Equal(util.GIBIBYTE * 20))
		})

		It("should fail if a volume exists but does not fit in size", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-available-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(30)),
					Status:           new(stackitclient.VolumeAvailableStatus),
					AvailabilityZone: "eu01",
				},
			}, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.AlreadyExists))
		})

		It("should fail if a volume exists but is not available", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-available-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(stackitclient.VolumeAttachedStatus),
					AvailabilityZone: "eu01",
				},
			}, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("is not in available state"))
		})

		It("should delete an existing volume in error state when cleanup is enabled", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}
			fakeCs.Driver.deleteVolumesInErrorState = true

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-error-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(stackitclient.VolumeErrorStatus),
					AvailabilityZone: "eu01",
				},
			}, nil)
			iaasClient.EXPECT().DeleteVolume(gomock.Any(), "existing-error-volume-id").Return(nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("is not in available state"))
		})

		It("should not delete an existing volume in ERROR_RESTORING-BACKUP state when cleanup is enabled", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}
			fakeCs.Driver.deleteVolumesInErrorState = true

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-restore-error-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new("ERROR_RESTORING-BACKUP"),
					AvailabilityZone: "eu01",
				},
			}, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("is not in available state"))
		})

		DescribeTable("should resume waiting for an existing volume in a provisioning state",
			func(provisioningStatus string) {
				req := &csi.CreateVolumeRequest{
					Name:               "new volume",
					VolumeCapabilities: stdVolCaps,
					CapacityRange:      stdCapRange,
				}

				existingVol := iaas.Volume{
					Id:               new("existing-provisioning-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(provisioningStatus),
					AvailabilityZone: "eu01",
				}
				availableVol := &iaas.Volume{
					Id:               new("existing-provisioning-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(stackitclient.VolumeAvailableStatus),
					AvailabilityZone: "eu01",
					Source:           &iaas.VolumeSource{Id: "backup-id", Type: string(stackitclient.BackupSource)},
				}

				iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{existingVol}, nil)
				iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), "existing-provisioning-volume-id", []string{stackitclient.VolumeAvailableStatus}, gomock.Any()).
					Return(availableVol, nil)

				resp, err := fakeCs.CreateVolume(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
				Expect(resp).NotTo(BeNil())
				Expect(resp.Volume.VolumeId).To(Equal("existing-provisioning-volume-id"))
				Expect(resp.Volume.CapacityBytes).To(Equal(util.GIBIBYTE * 20))
			},
			Entry("CREATING", stackitclient.VolumeCreatingStatus),
			Entry("RESTORING-BACKUP", stackitclient.VolumeRestoringBackupStatus),
			Entry("DOWNLOADING", stackitclient.VolumeDownloadingStatus),
		)

		It("should return DeadlineExceeded when waiting on an existing provisioning volume hits context deadline", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id:               new("existing-provisioning-volume-id"),
					Name:             new("new volume"),
					Size:             new(int64(20)),
					Status:           new(stackitclient.VolumeRestoringBackupStatus),
					AvailabilityZone: "eu01",
				},
			}, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), "existing-provisioning-volume-id", gomock.Any(), gomock.Any()).
				Return(nil, fmt.Errorf("timeout: %w", context.DeadlineExceeded))

			_, err := fakeCs.CreateVolume(ctx, req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.DeadlineExceeded))
		})

		It("should fail if more than one volume with the same name are available", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{
				{
					Id: new("volume-0"),
				},
				{
					Id: new("volume-1"),
				},
			}, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("Multiple volumes reported by Cinder with same name"))
		})

		Context("content source", func() {
			var req *csi.CreateVolumeRequest

			BeforeEach(func() {
				req = &csi.CreateVolumeRequest{
					Name:               "new volume",
					VolumeCapabilities: stdVolCaps,
					CapacityRange:      stdCapRange,
					Parameters: map[string]string{
						"type":              "perf1",
						"encrypted":         "true",
						"kmsServiceAccount": "sa",
						"kmsKeyID":          "kid",
						"kmsKeyringID":      "krid",
						"kmsKeyVersion":     "1",
					},
					AccessibilityRequirements: &csi.TopologyRequirement{
						Requisite: []*csi.Topology{
							{
								Segments: map[string]string{activeTopologyKey(false): "eu01"},
							},
						},
					},
				}

				iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)
			})

			DescribeTable("should create the volume from the resolved source",
				func(content *csi.VolumeContentSource, mockSource func(), expectedSource *iaas.VolumeSource) {
					req.VolumeContentSource = content
					mockSource()

					vol := &iaas.Volume{Id: new("volume-id"), AvailabilityZone: "eu01", Size: new(int64(20))}
					var captured iaas.CreateVolumePayload
					iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).
						DoAndReturn(func(_ context.Context, payload iaas.CreateVolumePayload) (*iaas.Volume, error) {
							captured = payload
							return vol, nil
						})
					iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).Return(vol, nil)

					_, err := fakeCs.CreateVolume(context.Background(), req)
					Expect(err).ToNot(HaveOccurred())
					Expect(captured.Source).To(Equal(expectedSource))
				},
				Entry("snapshot", snapshotContentSource("snapshot-id"),
					func() {
						iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").
							Return(&iaas.Snapshot{Status: new("AVAILABLE"), AvailabilityZone: new("eu01"), Encrypted: new(true)}, nil)
					},
					&iaas.VolumeSource{Id: "snapshot-id", Type: "snapshot"}),
				Entry("backup", snapshotContentSource("backup-id"),
					func() {
						iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
						iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").
							Return(&iaas.Backup{Status: new("AVAILABLE"), Encrypted: new(true)}, nil)
					},
					&iaas.VolumeSource{Id: "backup-id", Type: "backup"}),
				Entry("volume", volumeContentSource(),
					func() {
						iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").
							Return(&iaas.Volume{Status: new("AVAILABLE"), AvailabilityZone: "eu01", Encrypted: new(true)}, nil)
					},
					&iaas.VolumeSource{Id: "volume-source-id", Type: "volume"}),
			)

			It("should fail without creating a volume if the source cannot be resolved", func() {
				req.VolumeContentSource = volumeContentSource()
				iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").Return(nil, notFoundError())

				_, err := fakeCs.CreateVolume(context.Background(), req)
				Expect(status.Code(err)).To(Equal(codes.NotFound))
			})
		})

		It("should fail without creating a volume if the payload cannot be built", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
				Parameters:         map[string]string{"encrypted": "not-a-bool"},
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
		})

		It("should fail if the final call to CreateVolume fails", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("injected error"))

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("CreateVolume failed with error injected error"))
		})

		It("should fail if the created volume is not available within time", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)

			vol := &iaas.Volume{
				Id:               new("volume-id"),
				Name:             new("new volume"),
				AvailabilityZone: "eu01",
				Size:             new(int64(20)),
			}

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(vol, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).
				Return(nil, fmt.Errorf("injected error"))

			_, err := fakeCs.CreateVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.Internal))
			Expect(err.Error()).To(ContainSubstring("failed getting available in time"))
		})

		It("should return DeadlineExceeded when waiting for the newly created volume exceeds the context deadline", func() {
			req := &csi.CreateVolumeRequest{
				Name:               "new volume",
				VolumeCapabilities: stdVolCaps,
				CapacityRange:      stdCapRange,
			}

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()

			iaasClient.EXPECT().GetVolumesByName(gomock.Any(), "new volume").Return([]iaas.Volume{}, nil)

			vol := &iaas.Volume{
				Id:               new("volume-id"),
				Name:             new("new volume"),
				AvailabilityZone: "eu01",
				Size:             new(int64(20)),
			}

			iaasClient.EXPECT().CreateVolume(gomock.Any(), gomock.Any()).Return(vol, nil)
			iaasClient.EXPECT().WaitVolumeTargetStatusWithCustomBackoff(gomock.Any(), vol.GetId(), gomock.Any(), gomock.Any()).
				Return(nil, fmt.Errorf("timeout: %w", context.DeadlineExceeded))

			_, err := fakeCs.CreateVolume(ctx, req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.DeadlineExceeded))
		})
	})

	Describe("resolveVolumeSource", func() {
		DescribeTable("should resolve the content source",
			func(content *csi.VolumeContentSource, mockSource func(), expectedSource *iaas.VolumeSource, expectedCode codes.Code) {
				mockSource()

				source, _, err := fakeCs.resolveVolumeSource(context.Background(), content, "eu01")
				Expect(status.Code(err)).To(Equal(expectedCode))
				Expect(source).To(Equal(expectedSource))
			},
			Entry("no content source: fresh volume, no IaaS calls", nil,
				func() {},
				nil, codes.OK),
			Entry("snapshot available in the same AZ", snapshotContentSource("snapshot-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").
						Return(&iaas.Snapshot{Status: new("AVAILABLE"), AvailabilityZone: new("eu01")}, nil)
				},
				&iaas.VolumeSource{Id: "snapshot-id", Type: "snapshot"}, codes.OK),
			Entry("snapshot cannot be retrieved", snapshotContentSource("snapshot-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").Return(nil, fmt.Errorf("injected error"))
				},
				nil, codes.Internal),
			Entry("snapshot not yet available", snapshotContentSource("snapshot-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").
						Return(&iaas.Snapshot{Status: new("creating"), AvailabilityZone: new("eu01")}, nil)
				},
				nil, codes.Unavailable),
			Entry("snapshot without status", snapshotContentSource("snapshot-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").
						Return(&iaas.Snapshot{AvailabilityZone: new("eu01")}, nil)
				},
				nil, codes.Unavailable),
			Entry("snapshot in another AZ", snapshotContentSource("snapshot-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "snapshot-id").
						Return(&iaas.Snapshot{Status: new("AVAILABLE"), AvailabilityZone: new("eu02")}, nil)
				},
				nil, codes.ResourceExhausted),
			Entry("snapshot not found, backup available", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").
						Return(&iaas.Backup{Status: new("AVAILABLE")}, nil)
				},
				&iaas.VolumeSource{Id: "backup-id", Type: "backup"}, codes.OK),
			Entry("snapshot not found, backup available in another AZ: AZ is not checked for backups", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").
						Return(&iaas.Backup{Status: new("AVAILABLE"), AvailabilityZone: new("eu02")}, nil)
				},
				&iaas.VolumeSource{Id: "backup-id", Type: "backup"}, codes.OK),
			Entry("snapshot not found, backup not found", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").Return(nil, notFoundError())
				},
				nil, codes.NotFound),
			Entry("snapshot not found, backup cannot be retrieved", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").Return(nil, fmt.Errorf("injected error"))
				},
				nil, codes.Internal),
			Entry("snapshot not found, backup not yet available", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").
						Return(&iaas.Backup{Status: new("creating")}, nil)
				},
				nil, codes.Unavailable),
			Entry("snapshot not found, backup without status", snapshotContentSource("backup-id"),
				func() {
					iaasClient.EXPECT().GetSnapshot(gomock.Any(), "backup-id").Return(nil, notFoundError())
					iaasClient.EXPECT().GetBackup(gomock.Any(), "backup-id").Return(&iaas.Backup{}, nil)
				},
				nil, codes.Unavailable),
			Entry("volume in the same AZ", volumeContentSource(),
				func() {
					iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").
						Return(&iaas.Volume{Status: new("AVAILABLE"), AvailabilityZone: "eu01"}, nil)
				},
				&iaas.VolumeSource{Id: "volume-source-id", Type: "volume"}, codes.OK),
			Entry("volume not found", volumeContentSource(),
				func() {
					iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").Return(nil, notFoundError())
				},
				nil, codes.NotFound),
			Entry("volume cannot be retrieved", volumeContentSource(),
				func() {
					iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").Return(nil, fmt.Errorf("injected error"))
				},
				nil, codes.Internal),
			Entry("volume in another AZ", volumeContentSource(),
				func() {
					iaasClient.EXPECT().GetVolume(gomock.Any(), "volume-source-id").
						Return(&iaas.Volume{Status: new("AVAILABLE"), AvailabilityZone: "eu02"}, nil)
				},
				nil, codes.ResourceExhausted),
		)
	})

	Describe("buildCreateVolumePayload", func() {
		encryptionParams := func(overrides map[string]string) map[string]string {
			params := map[string]string{
				"type":              "perf1",
				"encrypted":         "true",
				"kmsServiceAccount": "sa",
				"kmsKeyID":          "kid",
				"kmsKeyringID":      "krid",
				"kmsKeyVersion":     "1",
			}
			for k, v := range overrides {
				if v == "" {
					delete(params, k)
				} else {
					params[k] = v
				}
			}
			return params
		}
		expectedPayload := func(performanceClass *string, source *iaas.VolumeSource, encryption *iaas.VolumeEncryptionParameter) *iaas.CreateVolumePayload {
			return &iaas.CreateVolumePayload{
				Name:                 new("vol"),
				Size:                 new(int64(20)),
				AvailabilityZone:     "eu01",
				PerformanceClass:     performanceClass,
				Source:               source,
				EncryptionParameters: encryption,
			}
		}
		kekAll := &iaas.VolumeEncryptionParameter{KekKeyId: "kid", KekKeyVersion: 1, KekKeyringId: "krid", ServiceAccount: "sa"}
		snapshotSource := &iaas.VolumeSource{Id: "src", Type: "snapshot"}
		backupSource := &iaas.VolumeSource{Id: "src", Type: "backup"}
		volumeSource := &iaas.VolumeSource{Id: "src", Type: "volume"}

		DescribeTable("should build the payload for a fresh volume",
			func(params map[string]string, expected *iaas.CreateVolumePayload, expectedCode codes.Code) {
				volParams, err := createParameterConfig(params)
				Expect(err).ToNot(HaveOccurred())

				payload, err := buildCreateVolumePayload("vol", 20, "eu01", volParams, nil, false)
				Expect(status.Code(err)).To(Equal(expectedCode))
				Expect(payload).To(Equal(expected))
			},
			Entry("fresh, no parameters", nil,
				expectedPayload(nil, nil, nil), codes.OK),
			Entry("fresh, performance class", map[string]string{"type": "perf1"},
				expectedPayload(new("perf1"), nil, nil), codes.OK),
			Entry("fresh, encrypted=false: no encryption parameters", encryptionParams(map[string]string{"encrypted": "false"}),
				expectedPayload(new("perf1"), nil, nil), codes.OK),
			Entry("fresh, encrypted=true", encryptionParams(nil),
				expectedPayload(new("perf1"), nil, kekAll), codes.OK),
			Entry("fresh, encrypted=true with kmsProjectID", encryptionParams(map[string]string{"kmsProjectID": "kms-project"}),
				expectedPayload(new("perf1"), nil, &iaas.VolumeEncryptionParameter{
					KekKeyId: "kid", KekKeyVersion: 1, KekKeyringId: "krid", ServiceAccount: "sa", KekProjectId: new("kms-project"),
				}), codes.OK),
			Entry("fresh, encrypted not a boolean", encryptionParams(map[string]string{"encrypted": "yes please"}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true without type", encryptionParams(map[string]string{"type": ""}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true without kmsServiceAccount", encryptionParams(map[string]string{"kmsServiceAccount": ""}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true without kmsKeyID", encryptionParams(map[string]string{"kmsKeyID": ""}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true without kmsKeyringID", encryptionParams(map[string]string{"kmsKeyringID": ""}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true without kmsKeyVersion", encryptionParams(map[string]string{"kmsKeyVersion": ""}),
				nil, codes.InvalidArgument),
			Entry("fresh, encrypted=true with non-integer kmsKeyVersion", encryptionParams(map[string]string{"kmsKeyVersion": "v1"}),
				nil, codes.InvalidArgument),
		)

		DescribeTable("should build the payload for a restore",
			func(params map[string]string, source *iaas.VolumeSource, sourceEncrypted bool, expected *iaas.CreateVolumePayload, expectedCode codes.Code) {
				volParams, err := createParameterConfig(params)
				Expect(err).ToNot(HaveOccurred())

				payload, err := buildCreateVolumePayload("vol", 20, "eu01", volParams, source, sourceEncrypted)
				Expect(status.Code(err)).To(Equal(expectedCode))
				Expect(payload).To(Equal(expected))
			},
			// the source governs encryption, the performance class is kept only for backups
			Entry("snapshot, encrypted=true from encrypted source: performance class dropped, no encryption parameters", encryptionParams(nil), snapshotSource, true,
				expectedPayload(nil, snapshotSource, nil), codes.OK),
			Entry("backup, encrypted=true from encrypted source: performance class kept, no encryption parameters", encryptionParams(nil), backupSource, true,
				expectedPayload(new("perf1"), backupSource, nil), codes.OK),
			Entry("volume, encrypted=true from encrypted source: performance class dropped, no encryption parameters", encryptionParams(nil), volumeSource, true,
				expectedPayload(nil, volumeSource, nil), codes.OK),
			Entry("backup, encrypted=false from unencrypted source", map[string]string{"type": "perf1", "encrypted": "false"}, backupSource, false,
				expectedPayload(new("perf1"), backupSource, nil), codes.OK),
			Entry("backup, encrypted unset from unencrypted source", map[string]string{"type": "perf1"}, backupSource, false,
				expectedPayload(new("perf1"), backupSource, nil), codes.OK),
			Entry("backup, encrypted=true from encrypted source: KMS parameters are not validated", encryptionParams(map[string]string{"kmsKeyID": ""}), backupSource, true,
				expectedPayload(new("perf1"), backupSource, nil), codes.OK),
			// the requested encryption must match the source
			Entry("backup, encrypted=true from unencrypted source", encryptionParams(nil), backupSource, false,
				nil, codes.InvalidArgument),
			Entry("backup, encrypted=false from encrypted source", map[string]string{"type": "perf1", "encrypted": "false"}, backupSource, true,
				nil, codes.InvalidArgument),
			Entry("backup, encrypted unset from encrypted source: unset means false", map[string]string{"type": "perf1"}, backupSource, true,
				nil, codes.InvalidArgument),
			Entry("snapshot, encrypted unset from encrypted source", map[string]string{"type": "perf1"}, snapshotSource, true,
				nil, codes.InvalidArgument),
			Entry("volume, encrypted unset from encrypted source", map[string]string{"type": "perf1"}, volumeSource, true,
				nil, codes.InvalidArgument),
			Entry("backup, encrypted not a boolean", encryptionParams(map[string]string{"encrypted": "yes please"}), backupSource, true,
				nil, codes.InvalidArgument),
		)
	})

	Describe("DeleteVolume", func() {
		It("should return error when Volume ID is not provided", func() {
			req := &csi.DeleteVolumeRequest{}
			_, err := fakeCs.DeleteVolume(context.Background(), req)
			Expect(err).Should(Equal(status.Error(codes.InvalidArgument, "DeleteVolume Volume ID must be provided")))
		})
		It("should succeed when Volume ID is provided", func() {
			req := &csi.DeleteVolumeRequest{
				VolumeId: "fake",
			}
			iaasClient.EXPECT().DeleteVolume(gomock.Any(), req.VolumeId).Return(nil)
			_, err := fakeCs.DeleteVolume(context.Background(), req)
			Expect(err).ShouldNot(HaveOccurred())
		})
	})
	Describe("ListVolumes", func() {
		It("should correctly produce ListVolumesResponse_Entry response", func() {
			req := &csi.ListVolumesRequest{
				MaxEntries:    10,
				StartingToken: "",
			}
			expectedVolumeResponseList := []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId:      "fake",
						CapacityBytes: 10 * util.GIBIBYTE,
					},
				},
				{
					Volume: &csi.Volume{
						VolumeId:      "fake1",
						CapacityBytes: 10 * util.GIBIBYTE,
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{"serverID"},
					},
				},
			}
			// Pagination is not supported by the API yet, so the arguments are ignored
			iaasClient.EXPECT().ListVolumes(gomock.Any(), gomock.Any(), gomock.Any()).Return([]iaas.Volume{
				{
					Id:     new("fake"),
					Status: new("AVAILABLE"),
					Name:   new("fake"),
					Size:   new(int64(10)),
				},
				{
					Id:       new("fake1"),
					Status:   new("AVAILABLE"),
					Name:     new("fake1"),
					Size:     new(int64(10)),
					ServerId: new("serverID"),
				},
			}, "", nil)
			resp, err := fakeCs.ListVolumes(context.Background(), req)
			Expect(err).Should(Not(HaveOccurred()))
			Expect(resp.GetEntries()).Should(Equal(expectedVolumeResponseList))
		})
	})
	Describe("ControllerPublishVolume", func() {
		It("should attach the volume without any pre-checks", func() {
			req := &csi.ControllerPublishVolumeRequest{
				VolumeId:         "fake",
				NodeId:           "fake",
				VolumeCapability: stdVolCap,
			}
			iaasClient.EXPECT().AttachVolume(gomock.Any(), req.NodeId, req.VolumeId, gomock.Any()).Return(nil)
			iaasClient.EXPECT().WaitDiskAttached(gomock.Any(), req.NodeId, req.VolumeId).Return(nil)
			_, err := fakeCs.ControllerPublishVolume(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
		})

		It("should return failed precondition when the attach API reports a conflict", func() {
			req := &csi.ControllerPublishVolumeRequest{
				VolumeId:         "fake",
				NodeId:           "fake",
				VolumeCapability: stdVolCap,
			}
			iaasClient.EXPECT().AttachVolume(gomock.Any(), req.NodeId, req.VolumeId, gomock.Any()).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusConflict,
			})
			_, err := fakeCs.ControllerPublishVolume(context.Background(), req)
			Expect(status.Code(err)).To(Equal(codes.FailedPrecondition))
		})

		It("should return not found when the attach API reports not found", func() {
			req := &csi.ControllerPublishVolumeRequest{
				VolumeId:         "fake",
				NodeId:           "fake",
				VolumeCapability: stdVolCap,
			}
			iaasClient.EXPECT().AttachVolume(gomock.Any(), req.NodeId, req.VolumeId, gomock.Any()).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})
			_, err := fakeCs.ControllerPublishVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.NotFound))
		})

		It("should return resource exhausted when node cannot attach more disks", func() {
			req := &csi.ControllerPublishVolumeRequest{
				VolumeId:         "fake",
				NodeId:           "fake",
				VolumeCapability: stdVolCap,
			}
			iaasClient.EXPECT().AttachVolume(gomock.Any(), req.NodeId, req.VolumeId, gomock.Any()).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusForbidden,
				Body:       []byte("maximum allowed number of disk devices"),
			})

			_, err := fakeCs.ControllerPublishVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Code(err)).To(Equal(codes.ResourceExhausted))
			Expect(status.Convert(err).Message()).To(ContainSubstring("Server can't accept any more volumes"))
		})
	})
	Describe("ControllerUnpublishVolume", func() {
		It("should detach the volume without a server pre-check", func() {
			req := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: "fake",
				NodeId:   "fake",
			}
			iaasClient.EXPECT().DetachVolume(gomock.Any(), req.NodeId, req.VolumeId).Return(nil)
			iaasClient.EXPECT().WaitDiskDetached(gomock.Any(), req.NodeId, req.VolumeId).Return(nil)
			_, err := fakeCs.ControllerUnpublishVolume(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
		})

		It("should treat a not-found detach as success", func() {
			req := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: "fake",
				NodeId:   "fake",
			}
			iaasClient.EXPECT().DetachVolume(gomock.Any(), req.NodeId, req.VolumeId).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})
			_, err := fakeCs.ControllerUnpublishVolume(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
		})

		It("should verify the attachment state when IaaS rejects the detach of an already detached volume", func() {
			req := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: "fake",
				NodeId:   "fake",
			}
			iaasClient.EXPECT().DetachVolume(gomock.Any(), req.NodeId, req.VolumeId).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusBadRequest,
			})
			iaasClient.EXPECT().WaitDiskDetached(gomock.Any(), req.NodeId, req.VolumeId).Return(nil)
			_, err := fakeCs.ControllerUnpublishVolume(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
		})

		It("should fail when IaaS rejects the detach and the volume stays attached", func() {
			req := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: "fake",
				NodeId:   "fake",
			}
			iaasClient.EXPECT().DetachVolume(gomock.Any(), req.NodeId, req.VolumeId).Return(&oapierror.GenericOpenAPIError{
				StatusCode: http.StatusBadRequest,
			})
			iaasClient.EXPECT().WaitDiskDetached(gomock.Any(), req.NodeId, req.VolumeId).Return(fmt.Errorf("timed out"))
			_, err := fakeCs.ControllerUnpublishVolume(context.Background(), req)
			Expect(status.Convert(err).Code()).To(Equal(codes.Internal))
		})
	})
	Describe("ControllerGetVolume", func() {
		It("should get volume successfully", func() {
			req := &csi.ControllerGetVolumeRequest{
				VolumeId: "fake",
			}
			expectedVol := &iaas.Volume{
				ServerId: new("fake"),
				Size:     new(100 * util.GIBIBYTE),
			}
			iaasClient.EXPECT().GetVolume(gomock.Any(), req.VolumeId).Return(expectedVol, nil)
			resp, err := fakeCs.ControllerGetVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.GetStatus().GetPublishedNodeIds()[0]).To(Equal(expectedVol.GetServerId()))
			Expect(resp.GetStatus().GetPublishedNodeIds()).To(HaveLen(1))
		})
	})
	Describe("ControllerExpandVolume", func() {
		It("should expand volume successfully", func() {
			req := &csi.ControllerExpandVolumeRequest{
				VolumeId:      "fake",
				CapacityRange: stdCapRange,
			}
			volSizeGB := util.RoundUpSize(req.GetCapacityRange().GetRequiredBytes(), util.GIBIBYTE)
			iaasClient.EXPECT().GetVolume(gomock.Any(), req.VolumeId).Return(&iaas.Volume{
				Size:   new(int64(10)),
				Status: new(stackitclient.VolumeAvailableStatus),
			}, nil)
			iaasClient.EXPECT().ExpandVolume(gomock.Any(), req.VolumeId, stackitclient.VolumeAvailableStatus, iaas.ResizeVolumePayload{Size: volSizeGB}).Return(nil)
			iaasClient.EXPECT().WaitVolumeResized(gomock.Any(), req.VolumeId, volSizeGB).Return(nil)
			_, err := fakeCs.ControllerExpandVolume(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
		})
		It("should return error when the volume does not reach the requested size", func() {
			req := &csi.ControllerExpandVolumeRequest{
				VolumeId:      "fake",
				CapacityRange: stdCapRange,
			}
			volSizeGB := util.RoundUpSize(req.GetCapacityRange().GetRequiredBytes(), util.GIBIBYTE)
			iaasClient.EXPECT().GetVolume(gomock.Any(), req.VolumeId).Return(&iaas.Volume{
				Size:   new(int64(10)),
				Status: new(stackitclient.VolumeAvailableStatus),
			}, nil)
			iaasClient.EXPECT().ExpandVolume(gomock.Any(), req.VolumeId, stackitclient.VolumeAvailableStatus, iaas.ResizeVolumePayload{Size: volSizeGB}).Return(nil)
			iaasClient.EXPECT().WaitVolumeResized(gomock.Any(), req.VolumeId, volSizeGB).Return(fmt.Errorf("volume fake has size 10 GiB after resize, requested 20 GiB"))

			_, err := fakeCs.ControllerExpandVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Convert(err).Code()).To(Equal(codes.Internal))
			Expect(status.Convert(err).Message()).To(ContainSubstring("Volume fake not expanded to 20 GiB"))
			Expect(status.Convert(err).Message()).To(ContainSubstring("has size 10 GiB after resize"))
		})
		It("should not resize a volume that already has the requested size", func() {
			req := &csi.ControllerExpandVolumeRequest{
				VolumeId:      "fake",
				CapacityRange: stdCapRange,
			}
			iaasClient.EXPECT().GetVolume(gomock.Any(), req.VolumeId).Return(&iaas.Volume{
				Size:   new(int64(20)),
				Status: new(stackitclient.VolumeAvailableStatus),
			}, nil)

			resp, err := fakeCs.ControllerExpandVolume(context.Background(), req)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.GetCapacityBytes()).To(Equal(20 * util.GIBIBYTE))
			Expect(resp.GetNodeExpansionRequired()).To(BeTrue())
		})
		It("should return error when volume status is not available", func() {
			req := &csi.ControllerExpandVolumeRequest{
				VolumeId:      "fake",
				CapacityRange: stdCapRange,
			}

			volSizeGB := util.RoundUpSize(req.GetCapacityRange().GetRequiredBytes(), util.GIBIBYTE)
			iaasClient.EXPECT().GetVolume(gomock.Any(), req.VolumeId).Return(&iaas.Volume{
				Size:   new(int64(10)),
				Status: new("ERROR"),
			}, nil)
			iaasClient.EXPECT().ExpandVolume(gomock.Any(), req.VolumeId, "ERROR", iaas.ResizeVolumePayload{
				Size: volSizeGB,
			}).Return(fmt.Errorf("volume cannot be resized, when status is ERROR"))

			_, err := fakeCs.ControllerExpandVolume(context.Background(), req)
			Expect(err).To(HaveOccurred())
			Expect(status.Convert(err).Code()).To(Equal(codes.Internal))
			Expect(status.Convert(err).Message()).To(ContainSubstring("volume cannot be resized, when status is ERROR"))
		})
	})
	Describe("CreateSnapshot", func() {
		Context("Backup", func() {
			var req *csi.CreateSnapshotRequest
			JustBeforeEach(func() {
				req = &csi.CreateSnapshotRequest{
					SourceVolumeId: "fake",
					Name:           "fake-snapshot",
					Parameters:     map[string]string{"type": "backup"},
				}
			})
			It("should create backup successfully", func() {
				// TODO: Use once IaaS has extended the label regex to allow for forward slashes and dots
				expectedSnap := &iaas.Snapshot{
					Id:        new("fake-snapshot"),
					Name:      new("fake-snapshot"),
					Status:    new("AVAILABLE"),
					Size:      new(int64(10)),
					CreatedAt: new(time.Now()),
				}
				expectedBackup := &iaas.Backup{
					Id:         new("fake-backup"),
					Name:       new("fake-backup"),
					Status:     new("AVAILABLE"),
					SnapshotId: new("fake-snapshot"),
					Size:       new(int64(10)),
					VolumeId:   new(req.GetSourceVolumeId()),
					CreatedAt:  new(time.Now()),
				}

				iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{}, nil)

				// Backups are created from snapshots
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{}, "", nil)
				iaasClient.EXPECT().CreateSnapshot(gomock.Any(), gomock.Any()).Return(expectedSnap, nil)
				iaasClient.EXPECT().WaitSnapshotReady(gomock.Any(), "fake-snapshot").Return(expectedSnap.Status, nil)

				// Actually create the backup from the snapshot
				iaasClient.EXPECT().CreateBackup(gomock.Any(), "fake-snapshot", req.GetSourceVolumeId(), "fake-snapshot", gomock.Any()).Return(expectedBackup, nil)
				iaasClient.EXPECT().WaitBackupReady(gomock.Any(), "fake-backup", *expectedSnap.Size, stackitclient.BackupMaxDurationSecondsPerGBDefault).
					Return(new("AVAILABLE"), nil)
				iaasClient.EXPECT().GetBackup(gomock.Any(), "fake-backup").Return(expectedBackup, nil)

				// Remove the snapshot after the backup is created
				iaasClient.EXPECT().DeleteSnapshot(gomock.Any(), "fake-snapshot").Return(nil)

				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
			It("should skip snapshot creation when backup already exists", func() {
				expectedBackup := &iaas.Backup{
					Id:         new("fake-backup"),
					Name:       new("fake-backup"),
					Status:     new("AVAILABLE"),
					SnapshotId: new("fake-snapshot"),
					Size:       new(int64(10)),
					VolumeId:   new(req.GetSourceVolumeId()),
					CreatedAt:  new(time.Now()),
				}

				iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{*expectedBackup}, nil)
				iaasClient.EXPECT().WaitBackupReady(gomock.Any(), "fake-backup", int64(0), stackitclient.BackupMaxDurationSecondsPerGBDefault).Return(new("AVAILABLE"), nil)
				iaasClient.EXPECT().GetBackup(gomock.Any(), "fake-backup").Return(expectedBackup, nil)

				// Remove the snapshot after the backup is created
				iaasClient.EXPECT().DeleteSnapshot(gomock.Any(), *expectedBackup.SnapshotId).Return(nil)

				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
			It("should find multiple backups and report with error", func() {
				iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{
					{
						Id: new("fake-snapshot"),
					},
					{
						Id: new("fake-snapshot2"),
					},
				}, nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).To(HaveOccurred())
				Expect(status.Convert(err).Code()).To(Equal(codes.Internal))
				Expect(status.Convert(err).Message()).To(ContainSubstring("Multiple backups reported by Cinder with same name"))
			})
			It("should return error when backup is found with same name but different volSourceId", func() {
				expectedBackup := &iaas.Backup{
					Id:       new("fake-backup"),
					VolumeId: new("another-fake"),
				}

				iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{*expectedBackup}, nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).To(HaveOccurred())
				Expect(status.Convert(err).Code()).To(Equal(codes.AlreadyExists))
				Expect(status.Convert(err).Message()).To(ContainSubstring("Backup with given name already exists, with different source volume ID"))
			})
			It("should honor custom wait time for backup creation", func() {
				req.Parameters = map[string]string{
					stackitclient.BackupMaxDurationPerGB: "120",
					stackitclient.SnapshotType:           "backup",
				}

				customWaitTime, err := strconv.Atoi((req.Parameters)[stackitclient.BackupMaxDurationPerGB])
				Expect(err).To(Not(HaveOccurred()))

				// TODO: Use once IaaS has extended the label regex to allow for forward slashes and dots
				expectedSnap := &iaas.Snapshot{
					Id:        new("fake-snapshot"),
					Name:      new("fake-snapshot"),
					Status:    new("AVAILABLE"),
					Size:      new(int64(10)),
					CreatedAt: new(time.Now()),
				}
				expectedBackup := &iaas.Backup{
					Id:         new("fake-backup"),
					Name:       new("fake-backup"),
					Status:     new("AVAILABLE"),
					SnapshotId: new("fake-snapshot"),
					Size:       new(int64(10)),
					VolumeId:   new(req.GetSourceVolumeId()),
					CreatedAt:  new(time.Now()),
				}

				iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{}, nil)

				// Backups are created from snapshots
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{}, "", nil)
				iaasClient.EXPECT().CreateSnapshot(gomock.Any(), gomock.Any()).Return(expectedSnap, nil)
				iaasClient.EXPECT().WaitSnapshotReady(gomock.Any(), "fake-snapshot").Return(expectedSnap.Status, nil)

				// Actually create the backup from the snapshot
				iaasClient.EXPECT().CreateBackup(gomock.Any(), "fake-snapshot", req.GetSourceVolumeId(), "fake-snapshot", gomock.Any()).Return(expectedBackup, nil)
				iaasClient.EXPECT().WaitBackupReady(gomock.Any(), "fake-backup", *expectedSnap.Size, customWaitTime).Return(new("AVAILABLE"), nil)
				iaasClient.EXPECT().GetBackup(gomock.Any(), "fake-backup").Return(expectedBackup, nil)

				// Remove the snapshot after the backup is created
				iaasClient.EXPECT().DeleteSnapshot(gomock.Any(), "fake-snapshot").Return(nil)

				_, err = fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
		})
		Context("Snapshot", func() {
			var req *csi.CreateSnapshotRequest
			JustBeforeEach(func() {
				req = &csi.CreateSnapshotRequest{
					SourceVolumeId: "fake",
					Name:           "fake-snapshot",
					Parameters:     stdSnapParams,
				}
			})
			It("should create snapshot successfully", func() {
				expectedSnap := &iaas.Snapshot{
					Id:        new("fake-snapshot"),
					Name:      new("fake-snapshot45"),
					VolumeId:  "fake",
					Size:      new(int64(10)),
					CreatedAt: new(time.Now()),
				}
				// TODO: Again filters are not implemented yet by the API
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{}, "", nil)
				iaasClient.EXPECT().CreateSnapshot(gomock.Any(), gomock.Any()).Return(expectedSnap, nil)
				iaasClient.EXPECT().WaitSnapshotReady(gomock.Any(), "fake-snapshot").Return(expectedSnap.Status, nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
			It("should pass recognized snapshotter metadata when creating snapshots", func() {
				req.Parameters = map[string]string{
					stackitclient.SnapshotType:          "snapshot",
					sharedcsi.VolSnapshotNameKey:        "snapshot-name",
					sharedcsi.VolSnapshotNamespaceKey:   "snapshot-namespace",
					sharedcsi.VolSnapshotContentNameKey: "snapshot-content",
					"ignored":                           "value",
				}

				expectedSnap := &iaas.Snapshot{
					Id:        new("fake-snapshot"),
					Name:      new("fake-snapshot45"),
					VolumeId:  "fake",
					Status:    new("AVAILABLE"),
					Size:      new(int64(10)),
					CreatedAt: new(time.Now()),
				}

				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{}, "", nil)
				iaasClient.EXPECT().CreateSnapshot(gomock.Any(), gomock.Any()).
					DoAndReturn(func(_ context.Context, payload iaas.CreateSnapshotPayload) (*iaas.Snapshot, error) {
						Expect(payload.Labels).To(Equal(map[string]any{
							sharedcsi.VolSnapshotNameKey:        "snapshot-name",
							sharedcsi.VolSnapshotNamespaceKey:   "snapshot-namespace",
							sharedcsi.VolSnapshotContentNameKey: "snapshot-content",
						}))
						return expectedSnap, nil
					})
				iaasClient.EXPECT().WaitSnapshotReady(gomock.Any(), "fake-snapshot").Return(expectedSnap.Status, nil)

				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
			It("should return snapshot without creating a new one when already exists", func() {
				expectedSnap := &iaas.Snapshot{
					Id:        new("fake-snapshot"),
					Name:      new("fake-snapshot45"),
					VolumeId:  "fake",
					Status:    new("AVAILABLE"),
					Size:      new(int64(10)),
					CreatedAt: new(time.Now()),
				}

				// TODO: Again filters are not implemented yet by the API
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{*expectedSnap}, "", nil)
				iaasClient.EXPECT().WaitSnapshotReady(gomock.Any(), "fake-snapshot").Return(new("AVAILABLE"), nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).ToNot(HaveOccurred())
			})
			It("should fail when we find more than one snapshot with the same name", func() {
				// TODO: Again filters are not implemented yet by the API
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{
					{
						Id: new("fake-snapshot"),
					},
					{
						Id: new("fake-snapshot2"),
					},
				}, "", nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).To(HaveOccurred())
				Expect(status.Convert(err).Code()).To(Equal(codes.Internal))
				Expect(status.Convert(err).Message()).To(ContainSubstring("Multiple snapshots reported by Cinder with same name"))
			})
			It("should fail when snapshot name already exists but with different volume id", func() {
				// TODO: Again filters are not implemented yet by the API
				iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{
					{
						Id:       new("fake-snapshot"),
						VolumeId: "something-different",
					},
				}, "", nil)
				_, err := fakeCs.CreateSnapshot(context.Background(), req)
				Expect(err).To(HaveOccurred())
				Expect(status.Convert(err).Code()).To(Equal(codes.AlreadyExists))
				Expect(status.Convert(err).Message()).To(ContainSubstring("Snapshot with given name already exists, with different source volume ID"))
			})
		})
	})
	Describe("ListSnapshots", func() {
		It("should successfully list only one specific snapshot when SnapshotId in request != 0", func() {
			req := &csi.ListSnapshotsRequest{
				SnapshotId: "special-snapshot",
			}
			snapShotCreationTime := time.Now()
			expectedSnapshotListResponse := []*csi.ListSnapshotsResponse_Entry{
				{
					Snapshot: &csi.Snapshot{
						SnapshotId:     "special-snapshot",
						SizeBytes:      10 * util.GIBIBYTE,
						CreationTime:   timestamppb.New(snapShotCreationTime),
						SourceVolumeId: "fake",
						ReadyToUse:     true,
					},
				},
			}
			iaasClient.EXPECT().GetSnapshot(gomock.Any(), "special-snapshot").Return(&iaas.Snapshot{
				Id:        new("special-snapshot"),
				VolumeId:  "fake",
				Size:      new(int64(10)),
				CreatedAt: new(snapShotCreationTime),
			}, nil)
			resp, err := fakeCs.ListSnapshots(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
			Expect(resp.GetEntries()).Should(Equal(expectedSnapshotListResponse))
			Expect(resp.GetEntries()).To(HaveLen(1))
		})

		It("should fall back to a backup when the snapshot ID resolves to a backup", func() {
			req := &csi.ListSnapshotsRequest{
				SnapshotId: "special-backup",
			}
			backupCreationTime := time.Now()
			expectedSnapshotListResponse := []*csi.ListSnapshotsResponse_Entry{
				{
					Snapshot: &csi.Snapshot{
						SnapshotId:     "special-backup",
						SizeBytes:      10 * util.GIBIBYTE,
						CreationTime:   timestamppb.New(backupCreationTime),
						SourceVolumeId: "fake-volume",
						ReadyToUse:     true,
					},
				},
			}

			iaasClient.EXPECT().GetSnapshot(gomock.Any(), "special-backup").Return(nil, &oapierror.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})
			iaasClient.EXPECT().GetBackup(gomock.Any(), "special-backup").Return(&iaas.Backup{
				Id:        new("special-backup"),
				VolumeId:  new("fake-volume"),
				Size:      new(int64(10)),
				CreatedAt: new(backupCreationTime),
			}, nil)

			resp, err := fakeCs.ListSnapshots(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
			Expect(resp.GetEntries()).Should(Equal(expectedSnapshotListResponse))
			Expect(resp.GetEntries()).To(HaveLen(1))
		})

		It("should return an empty response when neither snapshot nor backup can be found", func() {
			req := &csi.ListSnapshotsRequest{
				SnapshotId: "missing-snapshot",
			}

			iaasClient.EXPECT().GetSnapshot(gomock.Any(), "missing-snapshot").Return(nil, &oapierror.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})
			iaasClient.EXPECT().GetBackup(gomock.Any(), "missing-snapshot").Return(nil, &oapierror.GenericOpenAPIError{
				StatusCode: http.StatusNotFound,
			})

			resp, err := fakeCs.ListSnapshots(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
			Expect(resp.GetEntries()).To(BeEmpty())
		})

		It("should successfully list snapshots and backups without imposing an order", func() {
			req := &csi.ListSnapshotsRequest{}

			firstSnapshotTime := time.Date(2024, time.January, 1, 10, 0, 0, 0, time.UTC)
			backupCreationTime := firstSnapshotTime.Add(1 * time.Hour)
			secondSnapshotTime := firstSnapshotTime.Add(2 * time.Hour)

			expectedSnapshotListResponse := []*csi.ListSnapshotsResponse_Entry{
				{
					Snapshot: &csi.Snapshot{
						SnapshotId:     "fake-snapshot",
						SizeBytes:      10 * util.GIBIBYTE,
						CreationTime:   timestamppb.New(firstSnapshotTime),
						SourceVolumeId: "something-different",
						ReadyToUse:     true,
					},
				},
				{
					Snapshot: &csi.Snapshot{
						SnapshotId:     "fake-backup",
						SizeBytes:      20 * util.GIBIBYTE,
						CreationTime:   timestamppb.New(backupCreationTime),
						SourceVolumeId: "something-different",
						ReadyToUse:     true,
					},
				},
				{
					Snapshot: &csi.Snapshot{
						SnapshotId:     "later-snapshot",
						SizeBytes:      30 * util.GIBIBYTE,
						CreationTime:   timestamppb.New(secondSnapshotTime),
						SourceVolumeId: "something-different",
						ReadyToUse:     true,
					},
				},
			}

			iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).Return([]iaas.Snapshot{
				{
					Id:        new("later-snapshot"),
					VolumeId:  "something-different",
					Size:      new(int64(30)),
					CreatedAt: new(secondSnapshotTime),
					Status:    new("AVAILABLE"),
				},
				{
					Id:        new("fake-snapshot"),
					VolumeId:  "something-different",
					Size:      new(int64(10)),
					CreatedAt: new(firstSnapshotTime),
					Status:    new("AVAILABLE"),
				},
			}, "", nil)
			iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).Return([]iaas.Backup{
				{
					Id:        new("fake-backup"),
					VolumeId:  new("something-different"),
					Size:      new(int64(20)),
					CreatedAt: new(backupCreationTime),
					Status:    new("AVAILABLE"),
				},
			}, nil)

			resp, err := fakeCs.ListSnapshots(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
			Expect(resp.GetEntries()).Should(ConsistOf(expectedSnapshotListResponse))
			Expect(resp.GetNextToken()).To(BeEmpty())
		})

		It("should pass the source volume filter to snapshots and backups", func() {
			req := &csi.ListSnapshotsRequest{
				SourceVolumeId: "volume-1",
			}

			expectedFilters := map[string]string{
				"Status":   stackitclient.SnapshotReadyStatus,
				"VolumeID": "volume-1",
			}

			iaasClient.EXPECT().ListSnapshots(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, filters map[string]string) ([]iaas.Snapshot, string, error) {
				Expect(filters).To(Equal(expectedFilters))
				return []iaas.Snapshot{}, "", nil
			})
			iaasClient.EXPECT().ListBackups(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, filters map[string]string) ([]iaas.Backup, error) {
				Expect(filters).To(Equal(expectedFilters))
				return []iaas.Backup{}, nil
			})

			resp, err := fakeCs.ListSnapshots(context.Background(), req)
			Expect(err).To(Not(HaveOccurred()))
			Expect(resp.GetEntries()).To(BeEmpty())
		})

	})
})

func snapshotContentSource(id string) *csi.VolumeContentSource {
	return &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: id}},
	}
}

func volumeContentSource() *csi.VolumeContentSource {
	return &csi.VolumeContentSource{
		Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: "volume-source-id"}},
	}
}

func notFoundError() error {
	return &oapierror.GenericOpenAPIError{StatusCode: http.StatusNotFound}
}
