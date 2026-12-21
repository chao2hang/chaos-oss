package op_test

import (
	"context"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestUpdateStorageMissingDriverDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	originalMountPath := "/missing-driver-old"
	storage := model.Storage{
		Driver:    "Local",
		MountPath: originalMountPath,
		Addition:  `{"root_folder_path":"."}`,
	}
	if err := db.CreateStorage(&storage); err != nil {
		t.Fatalf("failed to create storage in db: %v", err)
	}
	t.Cleanup(func() {
		_ = db.DeleteStorageById(storage.ID)
	})

	updated := storage
	updated.MountPath = "/missing-driver-new"
	if err := op.UpdateStorage(ctx, updated); err == nil {
		t.Fatal("expected update of an unloaded storage to fail")
	}

	got, err := db.GetStorageById(storage.ID)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if got.MountPath != originalMountPath {
		t.Fatalf("mount path changed despite failed update: got %q, want %q", got.MountPath, originalMountPath)
	}
}

func TestUpdateStorageDisableDropsDriver(t *testing.T) {
	ctx := context.Background()
	mountPath := "/disable-through-update"
	id, err := op.CreateStorage(ctx, model.Storage{
		Driver:    "Local",
		MountPath: mountPath,
		Addition:  `{"root_folder_path":"."}`,
	})
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	t.Cleanup(func() {
		_ = op.DeleteStorageById(context.Background(), id)
	})
	if !op.HasStorage(mountPath) {
		t.Fatal("storage should be loaded after creation")
	}

	storage, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	storage.Disabled = true
	if err := op.UpdateStorage(ctx, *storage); err != nil {
		t.Fatalf("failed to disable storage through update: %v", err)
	}
	if op.HasStorage(mountPath) {
		t.Fatal("disabled storage still has a loaded driver")
	}
	got, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if !got.Disabled {
		t.Fatal("storage should be marked disabled in db")
	}
}

func TestGetStorageVirtualFilesConcurrentDetails(t *testing.T) {
	ctx := context.Background()
	mountPaths := []string{
		"/virtual-details-test/a",
		"/virtual-details-test/a.balance",
		"/virtual-details-test/a.balance2",
		"/virtual-details-test/a.balance3",
		"/virtual-details-test/a.balance4",
	}
	for _, mountPath := range mountPaths {
		id, err := op.CreateStorage(ctx, model.Storage{
			Driver:    "Local",
			MountPath: mountPath,
			Addition:  `{"root_folder_path":"."}`,
		})
		if err != nil {
			t.Fatalf("failed to create storage %s: %v", mountPath, err)
		}
		t.Cleanup(func() {
			_ = op.DeleteStorageById(context.Background(), id)
		})
	}

	files := op.GetStorageVirtualFilesWithDetailsByPath(ctx, "/virtual-details-test", false, false, "")
	if len(files) != 1 {
		t.Fatalf("expected 1 virtual file, got %d", len(files))
	}
	if files[0] == nil || files[0].GetName() != "a" {
		t.Fatalf("unexpected virtual file: %#v", files[0])
	}
}
