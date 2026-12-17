package service

import (
	"errors"
	"path/filepath"
	"testing"

	"mynexus/core-api/internal/storage/sqlite"
)

func TestTransferReservationAllowsOnlyOneActiveTask(t *testing.T) {
	service := &TransferService{}

	first, err := service.claimTransfer()
	if err != nil {
		t.Fatalf("claim first transfer: %v", err)
	}
	if _, err := service.claimTransfer(); !errors.Is(err, ErrTransferInProgress) {
		t.Fatalf("second claim error = %v; want ErrTransferInProgress", err)
	}

	service.bindTransfer(first, "task-1")
	service.releaseTransfer(first)
	if _, err := service.claimTransfer(); !errors.Is(err, ErrTransferInProgress) {
		t.Fatalf("releasing old reservation cleared the bound task: error = %v", err)
	}

	service.releaseTransfer("task-1")
	if _, err := service.claimTransfer(); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}

func TestTransferCreateJobInitializesEmptyPreview(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "mynexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	books := NewBookService(store.DB(), t.TempDir())
	book, err := books.CreateBook("local-user", "epub", "upload")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewTransferService(store.DB(), books, nil, t.TempDir())

	job, err := svc.createJob(book.ID, TransferTypeImport, filepath.Join(t.TempDir(), "archive.zip"))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := svc.Get(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Preview != "" {
		t.Fatalf("expected empty preview_json for fresh import job, got %q", loaded.Preview)
	}
}
