package hostutil

import (
	"encoding/json"
	"testing"

	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/openshift/assisted-service/models"
)

func TestDiskByPathAliases(t *testing.T) {
	const (
		primary = "/dev/disk/by-path/pci-0000:46:00.0-ata-2.0"
		alias   = "/dev/disk/by-path/pci-0000:46:00.0-scsi-0:0:0:0"
	)
	var inventory models.Inventory
	data := []byte(`{"disks":[{"id":"disk-id","path":"/dev/sdb","by_path":"` + primary + `","by_paths":["` + primary + `","` + alias + `"],"installation_eligibility":{"eligible":true}}]}`)
	if err := json.Unmarshal(data, &inventory); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Disks) != 1 {
		t.Fatalf("expected one physical disk, got %d", len(inventory.Disks))
	}
	disk := inventory.Disks[0]
	if len(disk.ByPaths) != 2 || disk.ByPaths[0] != primary || disk.ByPaths[1] != alias {
		t.Fatalf("aliases lost while decoding inventory: %v", disk.ByPaths)
	}

	for _, deviceName := range []string{"/dev/sdb", primary, alias} {
		acceptable := GetAcceptableDisksWithHints(inventory.Disks, &bmh_v1alpha1.RootDeviceHints{DeviceName: deviceName})
		if len(acceptable) != 1 || acceptable[0] != disk {
			t.Errorf("hint %s did not match the disk", deviceName)
		}
	}
	for _, byPath := range []string{primary, alias} {
		if got := GetDiskByInstallationPath(inventory.Disks, byPath); got != disk {
			t.Errorf("installation path %s did not match the disk", byPath)
		}
	}
	if got := GetAcceptableDisksWithHints(inventory.Disks, &bmh_v1alpha1.RootDeviceHints{DeviceName: "/dev/disk/by-path/other"}); len(got) != 0 {
		t.Errorf("unrelated hint matched disks: %v", got)
	}

	legacy := &models.Disk{ByPath: primary, InstallationEligibility: models.DiskInstallationEligibility{Eligible: true}}
	if got := GetAcceptableDisksWithHints([]*models.Disk{legacy}, &bmh_v1alpha1.RootDeviceHints{DeviceName: primary}); len(got) != 1 || got[0] != legacy {
		t.Error("legacy by_path stopped matching")
	}
}
