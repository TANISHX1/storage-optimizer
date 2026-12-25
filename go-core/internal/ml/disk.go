package ml

import (
	"fmt"
	"syscall"

	"dentry/go-core/internal/models"
)

// GetDiskUsage queries the Linux kernel via statfs(2) for real partition capacity metrics.
func GetDiskUsage(path string) (models.DiskUsage, error) {
	if path == "" {
		path = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return models.DiskUsage{}, fmt.Errorf("statfs(%q) failed: %w", path, err)
	}

	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bfree * bsize
	avail := st.Bavail * bsize
	used := uint64(0)
	if total >= free {
		used = total - free
	}
	usedPct := 0.0
	if total > 0 {
		usedPct = (float64(used) / float64(total)) * 100.0
	}

	return models.DiskUsage{
		Path:        path,
		TotalBytes:  total,
		FreeBytes:   free,
		AvailBytes:  avail,
		UsedBytes:   used,
		UsedPercent: usedPct,
	}, nil
}
