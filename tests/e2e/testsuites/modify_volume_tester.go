/*
Copyright 2023 The Kubernetes Authors.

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

package testsuites

import (
	"context"
	"fmt"

	"github.com/kubernetes-sigs/aws-ebs-csi-driver/pkg/util"
	"github.com/kubernetes-sigs/aws-ebs-csi-driver/tests/e2e/driver"
	. "github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/api/storage/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

// ModifyVolumeTest will provision pod with attached volume, and test that modifying its pvc will modify the associated pv.
type ModifyVolumeTest struct {
	CreateVolumeParameters                map[string]string
	ModifyVolumeParameters                map[string]string
	ShouldResizeVolume                    bool
	ShouldTestInvalidModificationRecovery bool
	ExternalResizerOnly                   bool
}

var (
	invalidAnnotations = map[string]string{
		Iops: "1",
	}
	volumeSize = "10Gi" // Different from driver.MinimumSizeForVolumeType to simplify iops, throughput, volumeType modification
)

type ModifyTestType int64

const (
	VolumeModifierForK8s ModifyTestType = iota
	ExternalResizer
)

func (modifyVolumeTest *ModifyVolumeTest) Run(c clientset.Interface, ns *v1.Namespace, ebsDriver driver.PVTestDriver, testType ModifyTestType) {
	By("setting up pvc")
	volumeDetails := CreateVolumeDetails(modifyVolumeTest.CreateVolumeParameters, volumeSize)
	testVolume, _ := volumeDetails.SetupDynamicPersistentVolumeClaim(c, ns, ebsDriver)
	defer testVolume.Cleanup()

	parametersWithPrefix := PrefixAnnotations(util.GetDriverName()+"/", modifyVolumeTest.ModifyVolumeParameters)

	By("deploying pod continuously writing to volume")
	formatOptionMountPod := createPodWithVolume(c, ns, PodCmdContinuousWrite(DefaultMountPath), testVolume, volumeDetails)
	defer formatOptionMountPod.Cleanup()
	formatOptionMountPod.WaitForRunning()

	if modifyVolumeTest.ShouldTestInvalidModificationRecovery {
		By("modifying the pvc with invalid annotations")
		attemptInvalidModification(c, ns, testVolume)
	}

	By("modifying the pvc")
	var vacName string
	if testType == ExternalResizer {
		meta := metav1.ObjectMeta{
			Name:      formatOptionMountPod.pod.Name,
			Namespace: ns.Name,
		}
		if serverSupportsVolumeAttributesClassV1(c) {
			vac, err := c.StorageV1().VolumeAttributesClasses().Create(context.Background(), &storagev1.VolumeAttributesClass{
				ObjectMeta: meta,
				DriverName: util.GetDriverName(),
				Parameters: modifyVolumeTest.ModifyVolumeParameters,
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			vacName = vac.Name
		} else {
			vac, err := c.StorageV1beta1().VolumeAttributesClasses().Create(context.Background(), &v1beta1.VolumeAttributesClass{
				ObjectMeta: meta,
				DriverName: util.GetDriverName(),
				Parameters: modifyVolumeTest.ModifyVolumeParameters,
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			vacName = vac.Name
		}
	}

	var updatedPvcSize resource.Quantity
	if modifyVolumeTest.ShouldResizeVolume {
		By("resizing the pvc")
	}

	modifiedPvc, err := updatePvc(c, ns.Name, testVolume.persistentVolumeClaim.Name, func(pvc *v1.PersistentVolumeClaim) {
		if testType == VolumeModifierForK8s {
			AnnotatePvc(pvc, parametersWithPrefix)
		} else if testType == ExternalResizer {
			pvc.Spec.VolumeAttributesClassName = &vacName
		}
		if modifyVolumeTest.ShouldResizeVolume {
			updatedPvcSize = IncreasePvcObjectStorage(pvc, DefaultSizeIncreaseGi)
		}
	})
	framework.ExpectNoError(err, "failed to modify PVC %q", testVolume.persistentVolumeClaim.Name)
	framework.Logf("updated pvc: %s\n", modifiedPvc.Annotations)

	By("wait for and confirm pv modification")
	if testType == VolumeModifierForK8s {
		err = WaitForPvToModify(c, ns, testVolume.persistentVolume.Name, parametersWithPrefix, DefaultModificationTimeout, DefaultK8sAPIPollingInterval)
	} else if testType == ExternalResizer {
		err = WaitForVacToApplyToPv(c, ns, testVolume.persistentVolume.Name, *modifiedPvc.Spec.VolumeAttributesClassName, DefaultModificationTimeout, DefaultK8sAPIPollingInterval)
	}
	framework.ExpectNoError(err, fmt.Sprintf("fail to modify pv(%s): %v", modifiedPvc.Name, err))
	if modifyVolumeTest.ShouldResizeVolume {
		err = WaitForPvToResize(c, ns, testVolume.persistentVolume.Name, updatedPvcSize, DefaultResizeTimout, DefaultK8sAPIPollingInterval)
		framework.ExpectNoError(err, fmt.Sprintf("fail to resize pv(%s): %v", modifiedPvc.Name, err))
	}

	By("verifying volume properties")
	volumeID := testVolume.persistentVolume.Spec.CSI.VolumeHandle

	expected := BuildExpectedParameters(modifyVolumeTest.ModifyVolumeParameters, "")
	if modifyVolumeTest.ShouldResizeVolume {
		sizeGiB := util.BytesToGiB(updatedPvcSize.Value())
		expected.Size = &sizeGiB
	}

	VerifyVolumeProperties(volumeID, expected)
}

func attemptInvalidModification(c clientset.Interface, ns *v1.Namespace, testVolume *TestPersistentVolumeClaim) {
	modifiedPvc, err := updatePvc(c, ns.Name, testVolume.persistentVolumeClaim.Name, func(pvc *v1.PersistentVolumeClaim) {
		AnnotatePvc(pvc, invalidAnnotations)
	})
	framework.ExpectNoError(err, "failed to modify PVC %q", testVolume.persistentVolumeClaim.Name)
	framework.Logf("pvc %q/%q has been modified with invalid annotations: %s", ns.Name, modifiedPvc.Name, modifiedPvc.Annotations)
}

func serverSupportsVolumeAttributesClassV1(c clientset.Interface) bool {
	resources, err := c.Discovery().ServerResourcesForGroupVersion(storagev1.SchemeGroupVersion.String())
	if err != nil {
		return false
	}
	for _, r := range resources.APIResources {
		if r.Name == "volumeattributesclasses" {
			return true
		}
	}
	return false
}
