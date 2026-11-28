package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const vmDownloadChunkBytes int64 = 4 << 20 // 4 MiB chunks (fits within TOS 30s request timeout & supports resume)

// VMBlobReader is the minimal TOS read interface needed by AndroidVMImageManager
// (satisfied directly by *tos.Store).
type VMBlobReader interface {
	Open(ctx context.Context, key, version string) (io.ReadCloser, error)
	OpenRange(ctx context.Context, key string, start, size int64) (io.ReadCloser, error)
}

type VMImageStatus struct {
	OK              bool                `json:"ok"`
	State           string              `json:"state"` // not_installed | downloading | verifying | ready | error | canceled
	Phase           string              `json:"phase,omitempty"`
	Version         string              `json:"version,omitempty"`
	DownloadedBytes int64               `json:"downloaded_bytes"`
	TotalBytes      int64               `json:"total_bytes"`
	Error           string              `json:"error,omitempty"`
	Installed       *AndroidVMInstalled `json:"installed,omitempty"`
}

// AndroidVMImageManager manages on-demand download, SHA-256 verification,
// breakpoint resume, and deletion of the arm64 Alpine Linux VM image from
// Volcengine TOS.
type AndroidVMImageManager struct {
	mu     sync.Mutex
	status VMImageStatus
	cancel context.CancelFunc
	active bool
}

func NewAndroidVMImageManager() *AndroidVMImageManager {
	return &AndroidVMImageManager{
		status: VMImageStatus{OK: true, State: "not_installed"},
	}
}

func (m *AndroidVMImageManager) Status(vmDir string) VMImageStatus {
	m.mu.Lock()
	active := m.active
	cur := m.status
	m.mu.Unlock()
	if active {
		return cur
	}
	if inst, err := loadInstalledAndroidVM(vmDir); err == nil {
		return VMImageStatus{
			OK:              true,
			State:           "ready",
			Version:         inst.Version,
			DownloadedBytes: inst.TotalBytes,
			TotalBytes:      inst.TotalBytes,
			Installed:       &inst,
		}
	}
	if cur.State == "error" || cur.State == "canceled" {
		return cur
	}
	return VMImageStatus{OK: true, State: "not_installed"}
}

func (m *AndroidVMImageManager) StartDownload(vmDir, tosPrefix string, blobs VMBlobReader) VMImageStatus {
	if strings.TrimSpace(vmDir) == "" {
		return VMImageStatus{OK: false, State: "error", Error: "vm_dir is required"}
	}
	if blobs == nil {
		return VMImageStatus{OK: false, State: "error", Error: "TOS client is not configured"}
	}

	m.mu.Lock()
	if m.active {
		cur := m.status
		m.mu.Unlock()
		return cur
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.active = true
	m.status = VMImageStatus{
		OK:    true,
		State: "downloading",
		Phase: "fetching_manifest",
	}
	initial := m.status
	m.mu.Unlock()

	go m.runDownload(ctx, vmDir, tosPrefix, blobs)
	return initial
}

func (m *AndroidVMImageManager) CancelDownload() VMImageStatus {
	m.mu.Lock()
	cancel := m.cancel
	if cancel != nil {
		cancel()
	}
	cur := m.status
	m.mu.Unlock()
	return cur
}

func (m *AndroidVMImageManager) Delete(vmDir string) VMImageStatus {
	m.CancelDownload()
	// Wait briefly if a download goroutine is unwinding.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		active := m.active
		m.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.TrimSpace(vmDir) != "" {
		if entries, err := os.ReadDir(vmDir); err == nil {
			for _, entry := range entries {
				_ = os.RemoveAll(filepath.Join(vmDir, entry.Name()))
			}
		}
	}
	m.mu.Lock()
	m.status = VMImageStatus{OK: true, State: "not_installed"}
	cur := m.status
	m.mu.Unlock()
	return cur
}

func (m *AndroidVMImageManager) runDownload(ctx context.Context, vmDir, tosPrefix string, blobs VMBlobReader) {
	defer func() {
		if closer, ok := blobs.(io.Closer); ok {
			_ = closer.Close()
		}
		m.mu.Lock()
		m.active = false
		m.cancel = nil
		m.mu.Unlock()
	}()

	fail := func(err error) {
		state := "error"
		if errors.Is(err, context.Canceled) {
			state = "canceled"
		}
		m.mu.Lock()
		m.status = VMImageStatus{
			OK:              state == "canceled",
			State:           state,
			Version:         m.status.Version,
			DownloadedBytes: m.status.DownloadedBytes,
			TotalBytes:      m.status.TotalBytes,
			Error:           err.Error(),
		}
		m.mu.Unlock()
	}

	if err := os.MkdirAll(vmDir, 0700); err != nil {
		fail(err)
		return
	}

	manifestKey := vmManifestObjectKey(tosPrefix)
	manifest, err := fetchVMManifest(ctx, blobs, manifestKey)
	if err != nil {
		fail(fmt.Errorf("fetch manifest (%s): %w", manifestKey, err))
		return
	}
	if manifest.Arch != "arm64" {
		fail(fmt.Errorf("manifest arch %q is unsupported (arm64 required)", manifest.Arch))
		return
	}
	if manifest.Kernel.Key == "" || manifest.Kernel.Size <= 0 || manifest.Rootfs.Key == "" || manifest.Rootfs.Size <= 0 {
		fail(errors.New("manifest is missing kernel or rootfs metadata"))
		return
	}

	type downloadItem struct {
		phase    string
		filename string
		artifact AndroidVMArtifact
	}
	items := []downloadItem{
		{phase: "downloading_kernel", filename: "vmlinuz", artifact: manifest.Kernel},
	}
	if manifest.Initrd != nil && manifest.Initrd.Key != "" {
		items = append(items, downloadItem{phase: "downloading_initrd", filename: "initrd.img", artifact: *manifest.Initrd})
	}
	items = append(items, downloadItem{phase: "downloading_rootfs", filename: "rootfs.sqsh", artifact: manifest.Rootfs})

	var totalBytes int64
	for _, it := range items {
		totalBytes += it.artifact.Size
	}

	m.mu.Lock()
	m.status.Version = manifest.Version
	m.status.TotalBytes = totalBytes
	m.mu.Unlock()

	var completedBefore int64
	for _, it := range items {
		m.mu.Lock()
		m.status.State = "downloading"
		m.status.Phase = it.phase
		m.mu.Unlock()

		finalPath := filepath.Join(vmDir, it.filename)
		partPath := finalPath + "." + sanitizeVersionPart(manifest.Version) + ".part"

		err := downloadFileResumable(ctx, blobs, it.artifact, partPath, func(fileBytes int64) {
			m.mu.Lock()
			m.status.DownloadedBytes = completedBefore + fileBytes
			m.mu.Unlock()
		})
		if err != nil {
			fail(fmt.Errorf("%s: %w", it.filename, err))
			return
		}

		m.mu.Lock()
		m.status.State = "verifying"
		m.status.Phase = "verifying_" + it.filename
		m.mu.Unlock()

		if err := verifyFileDigest(partPath, it.artifact.Size, it.artifact.SHA256); err != nil {
			_ = os.Remove(partPath)
			fail(fmt.Errorf("verify %s: %w", it.filename, err))
			return
		}
		if err := os.Rename(partPath, finalPath); err != nil {
			fail(err)
			return
		}
		completedBefore += it.artifact.Size
		m.mu.Lock()
		m.status.DownloadedBytes = completedBefore
		m.mu.Unlock()
	}

	inst := AndroidVMInstalled{
		Version:     manifest.Version,
		Arch:        manifest.Arch,
		KernelFile:  "vmlinuz",
		RootfsFile:  "rootfs.sqsh",
		TotalBytes:  totalBytes,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}
	if manifest.Initrd != nil && manifest.Initrd.Key != "" {
		inst.InitrdFile = "initrd.img"
	} else {
		_ = os.Remove(filepath.Join(vmDir, "initrd.img"))
	}

	raw, err := json.MarshalIndent(inst, "", "  ")
	if err != nil {
		fail(err)
		return
	}
	tmpMeta := filepath.Join(vmDir, androidVMInstalledFile+".tmp")
	if err := os.WriteFile(tmpMeta, raw, 0600); err != nil {
		fail(err)
		return
	}
	if err := os.Rename(tmpMeta, filepath.Join(vmDir, androidVMInstalledFile)); err != nil {
		fail(err)
		return
	}

	m.mu.Lock()
	m.status = VMImageStatus{
		OK:              true,
		State:           "ready",
		Phase:           "ready",
		Version:         inst.Version,
		DownloadedBytes: totalBytes,
		TotalBytes:      totalBytes,
		Installed:       &inst,
	}
	m.mu.Unlock()
}

func vmManifestObjectKey(prefix string) string {
	cleaned := strings.Trim(strings.TrimSpace(prefix), "/")
	if cleaned == "" {
		return "android-vm/manifest.json"
	}
	return cleaned + "/android-vm/manifest.json"
}

func fetchVMManifest(ctx context.Context, blobs VMBlobReader, key string) (AndroidVMManifest, error) {
	rc, err := blobs.Open(ctx, key, "")
	if err != nil {
		return AndroidVMManifest{}, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return AndroidVMManifest{}, err
	}
	var manifest AndroidVMManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return AndroidVMManifest{}, err
	}
	return manifest, nil
}

func downloadFileResumable(ctx context.Context, blobs VMBlobReader, artifact AndroidVMArtifact, partPath string, onProgress func(int64)) error {
	var offset int64
	if info, err := os.Stat(partPath); err == nil {
		if info.Size() <= artifact.Size {
			offset = info.Size()
		} else {
			_ = os.Remove(partPath)
		}
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	if onProgress != nil {
		onProgress(offset)
	}

	for offset < artifact.Size {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := min(vmDownloadChunkBytes, artifact.Size-offset)
		rc, err := blobs.OpenRange(ctx, artifact.Key, offset, chunk)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(f, io.LimitReader(rc, chunk))
		closeErr := rc.Close()
		offset += n
		if onProgress != nil {
			onProgress(offset)
		}
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != chunk {
			return fmt.Errorf("short chunk read: got %d want %d", n, chunk)
		}
	}
	return f.Sync()
}

func verifyFileDigest(path string, expectedSize int64, expectedSHA256 string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if n != expectedSize {
		return fmt.Errorf("size mismatch: got %d want %d", n, expectedSize)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if expectedSHA256 != "" && !strings.EqualFold(got, strings.TrimSpace(expectedSHA256)) {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expectedSHA256)
	}
	return nil
}

func sanitizeVersionPart(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "v1"
	}
	return b.String()
}
