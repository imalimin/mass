// Command upload-android-vm-tos uploads built Android VM image artifacts
// (vmlinuz, optional initrd.img, rootfs.sqsh, manifest.json) to Volcengine TOS
// reusing the standard MASS_TOS_* environment variables and prefix.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/adapter/tos"
)

type vmArtifact struct {
	Key    string `json:"key"`
	Format string `json:"format,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type vmManifest struct {
	SchemaVersion int         `json:"schema_version"`
	Version       string      `json:"version"`
	Arch          string      `json:"arch"`
	MinAppVersion string      `json:"min_app_version"`
	Kernel        vmArtifact  `json:"kernel"`
	Initrd        *vmArtifact `json:"initrd,omitempty"`
	Rootfs        vmArtifact  `json:"rootfs"`
}

func main() {
	dir := flag.String("dir", "", "directory containing vmlinuz, optional initrd.img, and rootfs.sqsh")
	version := flag.String("version", "v1", "image version label")
	prefix := flag.String("prefix", envOr("MASS_TOS_PREFIX", "mass/"), "TOS object prefix (same as tos.prefix in mass.yaml)")
	minApp := flag.String("min-app-version", "0.1.0", "minimum compatible Android app version")
	dryRun := flag.Bool("dry-run", false, "only generate manifest.json locally without uploading to TOS")
	flag.Parse()

	if strings.TrimSpace(*dir) == "" {
		fmt.Fprintln(os.Stderr, "--dir is required")
		os.Exit(1)
	}
	if err := run(*dir, strings.TrimSpace(*version), strings.TrimSpace(*prefix), strings.TrimSpace(*minApp), *dryRun); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(dir, version, prefix, minApp string, dryRun bool) error {
	if version == "" || strings.ContainsAny(version, "/\\") {
		return fmt.Errorf("invalid version %q", version)
	}
	basePrefix := strings.Trim(prefix, "/")
	if basePrefix != "" {
		basePrefix += "/"
	}
	vmPrefix := basePrefix + "android-vm/"

	kernelPath := filepath.Join(dir, "vmlinuz")
	rootfsPath := filepath.Join(dir, "rootfs.sqsh")
	initrdPath := filepath.Join(dir, "initrd.img")

	kernelInfo, err := hashFile(kernelPath)
	if err != nil {
		return fmt.Errorf("kernel: %w", err)
	}
	rootfsInfo, err := hashFile(rootfsPath)
	if err != nil {
		return fmt.Errorf("rootfs: %w", err)
	}

	manifest := vmManifest{
		SchemaVersion: 1,
		Version:       version,
		Arch:          "arm64",
		MinAppVersion: minApp,
		Kernel: vmArtifact{
			Key:    vmPrefix + version + "/vmlinuz",
			Size:   kernelInfo.size,
			SHA256: kernelInfo.sha256,
		},
		Rootfs: vmArtifact{
			Key:    vmPrefix + version + "/rootfs.sqsh",
			Format: "squashfs",
			Size:   rootfsInfo.size,
			SHA256: rootfsInfo.sha256,
		},
	}

	hasInitrd := false
	if _, err := os.Stat(initrdPath); err == nil {
		initrdInfo, err := hashFile(initrdPath)
		if err != nil {
			return fmt.Errorf("initrd: %w", err)
		}
		manifest.Initrd = &vmArtifact{
			Key:    vmPrefix + version + "/initrd.img",
			Size:   initrdInfo.size,
			SHA256: initrdInfo.sha256,
		}
		hasInitrd = true
	}

	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	manifestRaw = append(manifestRaw, '\n')
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestRaw, 0644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", manifestPath)
	if dryRun {
		return nil
	}

	endpoint := os.Getenv("MASS_TOS_ENDPOINT")
	region := os.Getenv("MASS_TOS_REGION")
	bucket := os.Getenv("MASS_TOS_BUCKET")
	accessKey := os.Getenv("MASS_TOS_ACCESS_KEY")
	secretKey := os.Getenv("MASS_TOS_SECRET_KEY")
	if endpoint == "" || region == "" || bucket == "" || accessKey == "" || secretKey == "" {
		return errors.New("MASS_TOS_ENDPOINT, MASS_TOS_REGION, MASS_TOS_BUCKET, MASS_TOS_ACCESS_KEY, MASS_TOS_SECRET_KEY are required for upload")
	}

	store, err := tos.New(endpoint, region, bucket, accessKey, secretKey)
	if err != nil {
		return err
	}
	defer store.Client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	upload := func(localPath, key, media string) error {
		f, err := os.Open(localPath)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		fmt.Printf("uploading %s (%d bytes) -> tos://%s/%s\n", filepath.Base(localPath), info.Size(), bucket, key)
		_, err = store.Overwrite(ctx, key, f, info.Size(), media)
		return err
	}

	if err := upload(kernelPath, manifest.Kernel.Key, "application/octet-stream"); err != nil {
		return err
	}
	if hasInitrd {
		if err := upload(initrdPath, manifest.Initrd.Key, "application/octet-stream"); err != nil {
			return err
		}
	}
	if err := upload(rootfsPath, manifest.Rootfs.Key, "application/octet-stream"); err != nil {
		return err
	}
	manifestKey := vmPrefix + "manifest.json"
	fmt.Printf("uploading manifest.json -> tos://%s/%s\n", bucket, manifestKey)
	if _, err := store.Overwrite(ctx, manifestKey, bytes.NewReader(manifestRaw), int64(len(manifestRaw)), "application/json"); err != nil {
		return err
	}
	fmt.Println("Android VM image uploaded to TOS successfully.")
	return nil
}

type fileDigest struct {
	size   int64
	sha256 string
}

func hashFile(path string) (fileDigest, error) {
	f, err := os.Open(path)
	if err != nil {
		return fileDigest{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fileDigest{}, err
	}
	return fileDigest{size: n, sha256: hex.EncodeToString(h.Sum(nil))}, nil
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
