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

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	volumesnapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	awscloud "github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/cloud"
	ebscsidriver "github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/driver"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/tests/e2e/driver"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/tests/e2e/testsuites"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

var _ = Describe("[ebs-csi-e2e] [functional] [multi-az] [maz] [env] Multi-AZ Volume", func() {
	f := framework.NewDefaultFramework("ebs")
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged

	var (
		cs        clientset.Interface
		ec2Client *ec2.Client
		ns        *v1.Namespace
		ebsDriver driver.PVTestDriver
		testZones []string
	)

	BeforeEach(func() {
		cfg, err := config.LoadDefaultConfig(context.Background())
		Expect(err).NotTo(HaveOccurred())
		cs = f.ClientSet
		ec2Client = ec2.NewFromConfig(cfg)
		testZones = multiAZTestZones(context.Background(), ec2Client)
		ns = f.Namespace
		ebsDriver = driver.InitEbsCSIDriver()
	})

	It("should create a multi-AZ volume and verify standby AZ via EC2 API", func() {
		_, pv := setupMultiAZVolume(cs, ns, ebsDriver, testZones)
		assertMultiAZVolume(context.Background(), ec2Client, pv, testZones)
	})

	It("should fail over automatically when attached in the standby AZ", func() {
		pvc, pv := setupMultiAZVolume(cs, ns, ebsDriver, testZones)
		ebsVolume := getMultiAZVolume(context.Background(), ec2Client, pv.Spec.CSI.VolumeHandle)
		activeZone := aws.ToString(ebsVolume.AvailabilityZone)
		standbyZone := aws.ToString(ebsVolume.MultiAvailabilityZoneConfiguration.StandbyAvailabilityZones[0].AvailabilityZone)
		Expect(activeZone).NotTo(BeEmpty())
		Expect(standbyZone).NotTo(BeEmpty())
		Expect(standbyZone).NotTo(Equal(activeZone))

		firstPod := testsuites.NewTestPod(cs, ns, "echo 'maz-failover-test' > /mnt/test-1/data && sync")
		firstPod.SetNodeSelector(map[string]string{ebscsidriver.WellKnownZoneTopologyKey: activeZone})
		firstPod.SetupVolume(&pvc, "test-volume", "/mnt/test-1", false)
		firstPod.Create()
		firstPodCleaned := false
		DeferCleanup(func() {
			if !firstPodCleaned {
				firstPod.Cleanup()
			}
		})
		firstPod.WaitForSuccess()
		firstPod.Cleanup()
		firstPodCleaned = true

		Eventually(func() (int, error) {
			volume, err := describeMultiAZVolume(context.Background(), ec2Client, pv.Spec.CSI.VolumeHandle)
			return len(volume.Attachments), err
		}).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(BeZero())

		secondPod := testsuites.NewTestPod(cs, ns, "grep 'maz-failover-test' /mnt/test-1/data")
		secondPod.SetNodeSelector(map[string]string{ebscsidriver.WellKnownZoneTopologyKey: standbyZone})
		secondPod.SetupVolume(&pvc, "test-volume", "/mnt/test-1", false)
		secondPod.Create()
		DeferCleanup(secondPod.Cleanup)
		secondPod.WaitForSuccess()

		Eventually(func() (string, error) {
			volume, err := describeMultiAZVolume(context.Background(), ec2Client, pv.Spec.CSI.VolumeHandle)
			return aws.ToString(volume.AvailabilityZone), err
		}).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(Equal(standbyZone))
	})

	It("should expose multi-AZ NVMe metrics", func() {
		pvc, pv := setupMultiAZVolume(cs, ns, ebsDriver, testZones)
		volume := getMultiAZVolume(context.Background(), ec2Client, pv.Spec.CSI.VolumeHandle)
		activeZone := aws.ToString(volume.AvailabilityZone)
		Expect(activeZone).NotTo(BeEmpty())

		pod := testsuites.NewTestPod(cs, ns, "while true; do sleep 5; done")
		pod.SetNodeSelector(map[string]string{
			ebscsidriver.WellKnownZoneTopologyKey: activeZone,
			"kubernetes.io/os":                    "linux",
		})
		pod.SetupVolume(&pvc, "test-volume", "/mnt/test-1", false)
		pod.Create()
		DeferCleanup(pod.Cleanup)
		pod.WaitForRunning()

		runningPod, err := cs.CoreV1().Pods(ns.Name).Get(context.Background(), pod.GetName(), metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(runningPod.Spec.NodeName).NotTo(BeEmpty())

		nodePods, err := cs.CoreV1().Pods("kube-system").List(context.Background(), metav1.ListOptions{
			LabelSelector: "app=ebs-csi-node",
		})
		Expect(err).NotTo(HaveOccurred())

		nodePodName := ""
		for _, nodePod := range nodePods.Items {
			if nodePod.Spec.NodeName == runningPod.Spec.NodeName {
				nodePodName = nodePod.Name
				break
			}
		}
		Expect(nodePodName).NotTo(BeEmpty())

		Eventually(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return validateMultiAZMetrics(ctx, cs, nodePodName, pv.Spec.CSI.VolumeHandle)
		}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	It("should create a multi-AZ volume from snapshot", func() {
		snapshotrcs, err := restClient(testsuites.SnapshotAPIGroup, testsuites.APIVersionv1)
		Expect(err).NotTo(HaveOccurred())

		volumeBindingMode := storagev1.VolumeBindingWaitForFirstConsumer
		pod := testsuites.PodDetails{
			Cmd: "echo 'hello world' >> /mnt/test-1/data && grep 'hello world' /mnt/test-1/data && sync",
			Volumes: []testsuites.VolumeDetails{
				{
					CreateVolumeParameters: map[string]string{
						ebscsidriver.VolumeTypeKey:        awscloud.VolumeTypeGP3,
						ebscsidriver.FSTypeKey:            ebscsidriver.FSTypeExt4,
						ebscsidriver.ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					ClaimSize:             driver.MinimumSizeForVolumeType(awscloud.VolumeTypeGP3),
					VolumeBindingMode:     &volumeBindingMode,
					AllowedTopologyValues: testZones,
					VolumeMount:           testsuites.DefaultGeneratedVolumeMount,
				},
			},
		}
		restoredPod := testsuites.PodDetails{
			Cmd: "grep 'hello world' /mnt/test-1/data",
			Volumes: []testsuites.VolumeDetails{
				{
					CreateVolumeParameters: map[string]string{
						ebscsidriver.VolumeTypeKey:        awscloud.VolumeTypeGP3,
						ebscsidriver.FSTypeKey:            ebscsidriver.FSTypeExt4,
						ebscsidriver.ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
					},
					ClaimSize:             driver.MinimumSizeForVolumeType(awscloud.VolumeTypeGP3),
					VolumeBindingMode:     &volumeBindingMode,
					AllowedTopologyValues: testZones,
					VolumeMount:           testsuites.DefaultGeneratedVolumeMount,
				},
			},
		}
		test := testsuites.DynamicallyProvisionedVolumeSnapshotTest{
			CSIDriver:   ebsDriver,
			Pod:         pod,
			RestoredPod: restoredPod,
			ValidateFunc: func(snapshot *volumesnapshotv1.VolumeSnapshot) {
				pvcList, err := cs.CoreV1().PersistentVolumeClaims(ns.Name).List(context.Background(), metav1.ListOptions{})
				Expect(err).NotTo(HaveOccurred())

				restoredPVName := ""
				for _, pvc := range pvcList.Items {
					if pvc.Spec.DataSource != nil && pvc.Spec.DataSource.Name == snapshot.Name {
						restoredPVName = pvc.Spec.VolumeName
						break
					}
				}
				Expect(restoredPVName).NotTo(BeEmpty())

				pv, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), restoredPVName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())

				assertMultiAZVolume(context.Background(), ec2Client, pv, testZones)
			},
		}
		test.Run(cs, snapshotrcs, ns)
	})
})

func setupMultiAZVolume(cs clientset.Interface, ns *v1.Namespace, ebsDriver driver.PVTestDriver, testZones []string) (v1.PersistentVolumeClaim, *v1.PersistentVolume) {
	volumeBindingMode := storagev1.VolumeBindingImmediate
	volume := testsuites.VolumeDetails{
		CreateVolumeParameters: map[string]string{
			ebscsidriver.VolumeTypeKey:        awscloud.VolumeTypeGP3,
			ebscsidriver.FSTypeKey:            ebscsidriver.FSTypeExt4,
			ebscsidriver.ConfigurationTypeKey: string(types.MultiAzConfigurationTypeMultiAz1),
		},
		ClaimSize:             driver.MinimumSizeForVolumeType(awscloud.VolumeTypeGP3),
		VolumeBindingMode:     &volumeBindingMode,
		AllowedTopologyValues: testZones,
		VolumeMount:           testsuites.DefaultGeneratedVolumeMount,
	}

	tpvc, cleanup := volume.SetupDynamicPersistentVolumeClaim(cs, ns, ebsDriver)
	for i := range cleanup {
		DeferCleanup(cleanup[i])
	}
	pvc := tpvc.WaitForBound()
	pv, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), pvc.Spec.VolumeName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(pv.Spec.CSI).NotTo(BeNil())
	return pvc, pv
}

func multiAZTestZones(ctx context.Context, ec2Client *ec2.Client) []string {
	const availabilityZonesEnv = awsAvailabilityZonesEnv

	raw := os.Getenv(availabilityZonesEnv)
	if raw == "" {
		Skip(fmt.Sprintf("env %q not set", availabilityZonesEnv))
		return nil
	}

	output, err := ec2Client.DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{})
	Expect(err).NotTo(HaveOccurred())

	names := make(map[string]string, len(output.AvailabilityZones)*2)
	for _, zone := range output.AvailabilityZones {
		name := aws.ToString(zone.ZoneName)
		id := aws.ToString(zone.ZoneId)
		if name != "" {
			names[name] = name
		}
		if name != "" && id != "" {
			names[id] = name
		}
	}

	zones := make([]string, 0)
	seen := make(map[string]struct{})
	for _, value := range strings.Split(raw, ",") {
		configuredZone := strings.TrimSpace(value)
		Expect(configuredZone).NotTo(BeEmpty(), "availability zone must not be empty")
		zone := names[configuredZone]
		Expect(zone).NotTo(BeEmpty(), "availability zone %q is not available", configuredZone)
		Expect(seen).NotTo(HaveKey(zone), "availability zones must be unique")
		seen[zone] = struct{}{}
		zones = append(zones, zone)
	}
	Expect(len(zones)).To(BeNumerically(">=", 2), "multi-AZ tests require at least 2 AZs")
	return zones
}

func assertMultiAZVolume(ctx context.Context, ec2Client *ec2.Client, pv *v1.PersistentVolume, allowedZones []string) {
	Expect(pv.Spec.CSI).NotTo(BeNil())
	Expect(pv.Spec.CSI.VolumeHandle).NotTo(BeEmpty())
	Expect(pv.Spec.CSI.VolumeAttributes).To(HaveKeyWithValue(ebscsidriver.IsMultiAZKey, "true"))

	volume := getMultiAZVolume(ctx, ec2Client, pv.Spec.CSI.VolumeHandle)
	configuration := volume.MultiAvailabilityZoneConfiguration
	Expect(configuration.ConfigurationType).To(Equal(types.MultiAzConfigurationTypeMultiAz1))

	activeZone := aws.ToString(volume.AvailabilityZone)
	standbyZone := aws.ToString(configuration.StandbyAvailabilityZones[0].AvailabilityZone)
	Expect(activeZone).NotTo(BeEmpty())
	Expect(standbyZone).NotTo(BeEmpty())
	Expect(standbyZone).NotTo(Equal(activeZone))
	Expect(allowedZones).To(ContainElement(activeZone))
	Expect(allowedZones).To(ContainElement(standbyZone))

	Expect(pv.Spec.NodeAffinity).NotTo(BeNil())
	Expect(pv.Spec.NodeAffinity.Required).NotTo(BeNil())
	topologyZones := make(map[string]struct{})
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		zoneExpressions := 0
		for _, expression := range term.MatchExpressions {
			if expression.Key != ebscsidriver.WellKnownZoneTopologyKey {
				continue
			}
			zoneExpressions++
			Expect(expression.Operator).To(Equal(v1.NodeSelectorOpIn))
			Expect(expression.Values).NotTo(BeEmpty())
			for _, zone := range expression.Values {
				topologyZones[zone] = struct{}{}
			}
		}
		Expect(zoneExpressions).To(Equal(1), "each node selector term must have one zone expression")
	}
	Expect(topologyZones).To(HaveLen(2))
	Expect(topologyZones).To(HaveKey(activeZone))
	Expect(topologyZones).To(HaveKey(standbyZone))
}

func getMultiAZVolume(ctx context.Context, ec2Client *ec2.Client, volumeID string) types.Volume {
	volume, err := describeMultiAZVolume(ctx, ec2Client, volumeID)
	Expect(err).NotTo(HaveOccurred())
	return volume
}

func describeMultiAZVolume(ctx context.Context, ec2Client *ec2.Client, volumeID string) (types.Volume, error) {
	result, err := ec2Client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		VolumeIds: []string{volumeID},
	})
	if err != nil {
		return types.Volume{}, err
	}
	if len(result.Volumes) != 1 {
		return types.Volume{}, fmt.Errorf("DescribeVolumes returned %d volumes for %s", len(result.Volumes), volumeID)
	}

	volume := result.Volumes[0]
	configuration := volume.MultiAvailabilityZoneConfiguration
	if configuration == nil {
		return types.Volume{}, fmt.Errorf("volume %s has no multi-AZ configuration", volumeID)
	}
	if len(configuration.StandbyAvailabilityZones) != 1 {
		return types.Volume{}, fmt.Errorf("volume %s has %d standby availability zones", volumeID, len(configuration.StandbyAvailabilityZones))
	}
	return volume, nil
}

func validateMultiAZMetrics(ctx context.Context, cs clientset.Interface, podName, volumeID string) error {
	output, err := cs.CoreV1().RESTClient().Get().
		Namespace("kube-system").
		Resource("pods").
		Name(podName + ":3302").
		SubResource("proxy").
		Suffix("metrics").
		DoRaw(ctx)
	if err != nil {
		return err
	}

	for _, metric := range []struct {
		name   string
		values []string
	}{
		{name: "aws_ebs_csi_volume_health", values: []string{"0", "1"}},
		{name: "aws_ebs_csi_volume_failover_readiness", values: []string{"0", "1"}},
		{name: "aws_ebs_csi_volume_replication_data_state", values: []string{"0", "1", "2"}},
	} {
		valid := false
		for _, value := range metric.values {
			if hasVolumeMetricValue(string(output), metric.name, volumeID, value) {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("metric %s has no valid raw value for volume %s", metric.name, volumeID)
		}
	}
	return nil
}

func hasVolumeMetricValue(output, metric, volumeID, value string) bool {
	prefix := metric + "{"
	volumeLabel := `volume_id="` + volumeID + `"`
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, prefix) && strings.Contains(line, volumeLabel) && strings.HasSuffix(line, " "+value) {
			return true
		}
	}
	return false
}
