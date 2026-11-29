package service

import (
	"os"
	"testing"
)

func TestServiceIdentityUsesCurrentExecutable(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if GetBinaryPath() != executable {
		t.Fatalf("binary path = %q, want current executable %q", GetBinaryPath(), executable)
	}
	if manager := DetectServiceManager(); manager < ServiceUnknown || manager > ServiceBSDRC {
		t.Fatalf("invalid service manager: %d", manager)
	}
}

func TestUnsupportedServiceManagerActionsReturnErrors(t *testing.T) {
	if manager := DetectServiceManager(); manager != ServiceUnknown {
		t.Skipf("host service manager %v is available", manager)
	}
	for name, action := range map[string]func() error{
		"install": Install, "uninstall": Uninstall, "start": Start, "stop": Stop,
		"restart": Restart, "reload": Reload, "disable": Disable,
	} {
		t.Run(name, func(t *testing.T) {
			if err := action(); err == nil {
				t.Fatalf("%s succeeded without a supported service manager", name)
			}
		})
	}
	if !IsElevated() {
		t.Skip("elevation checks require administrator privileges in the test container")
	}
	if RequiresElevation("install") || RequiresElevation("help") {
		t.Fatal("service elevation policy returned unexpected values")
	}
	if !CanEscalate() {
		t.Fatal("an elevated process was not recognized as able to escalate")
	}
}

func TestVolumeCapacityForExistingDirectory(t *testing.T) {
	available, err := volumeCapacity(t.TempDir())
	if err != nil || available <= 0 {
		t.Fatalf("volume capacity = (%d, %v), want positive available space", available, err)
	}
}
