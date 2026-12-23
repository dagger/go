package main

// platform is the target's GOOS/GOARCH, as a Platform.
func (t target) platform() string {
	return t.goos + "/" + t.goarch
}
