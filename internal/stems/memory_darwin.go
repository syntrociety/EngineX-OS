package stems

import "os/exec"

// systemMemory reads macOS vm_stat (a Mac renderer's enginex-stemsd). Built only for macOS: the deck has no vm_stat.
func systemMemory() (uint64, bool) {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return 0, false
	}
	return vmStatAvailable(out)
}
