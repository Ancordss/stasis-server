package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCreateInstance(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	inst, err := s.CreateInstance(ctx, "  My instance  ")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if !uuidV4Re.MatchString(inst.ID) || len(inst.ID) != 36 {
		t.Fatalf("id is not a valid UUID v4: %q", inst.ID)
	}
	if inst.Name != "My instance" {
		t.Fatalf("Name = %q, want %q", inst.Name, "My instance")
	}
	if inst.State != InstanceStateStopped {
		t.Fatalf("State = %q, want %q", inst.State, InstanceStateStopped)
	}
	if inst.IsDefault {
		t.Fatal("IsDefault = true, want false")
	}
	if inst.ContainerID != "" {
		t.Fatalf("ContainerID = %q, want empty", inst.ContainerID)
	}
	if inst.CreatedAt.IsZero() || inst.UpdatedAt.IsZero() {
		t.Fatalf("zero timestamps: created=%v updated=%v", inst.CreatedAt, inst.UpdatedAt)
	}
	if inst.CreatedAt.Location() != time.UTC || inst.UpdatedAt.Location() != time.UTC {
		t.Fatalf("non-UTC timestamps: created=%v updated=%v", inst.CreatedAt.Location(), inst.UpdatedAt.Location())
	}
	if inst.UpdatedAt.Before(inst.CreatedAt) {
		t.Fatalf("UpdatedAt %v before CreatedAt %v", inst.UpdatedAt, inst.CreatedAt)
	}

	if _, err := s.CreateInstance(ctx, "   "); err == nil {
		t.Fatal("CreateInstance with empty name should fail")
	}
	if _, err := s.CreateInstance(ctx, ""); err == nil {
		t.Fatal("CreateInstance with empty name should fail")
	}

	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if got.ID != inst.ID || got.Name != inst.Name || got.State != inst.State || got.IsDefault != inst.IsDefault || got.ContainerID != inst.ContainerID {
		t.Fatalf("read instance divergent: got=%+v want=%+v", got, inst)
	}
	if !got.CreatedAt.Equal(inst.CreatedAt) || !got.UpdatedAt.Equal(inst.UpdatedAt) {
		t.Fatalf("divergent timestamps: got=(%v,%v) want=(%v,%v)", got.CreatedAt, got.UpdatedAt, inst.CreatedAt, inst.UpdatedAt)
	}
	if got.CreatedAt.Location() != time.UTC || got.UpdatedAt.Location() != time.UTC {
		t.Fatalf("read timestamps not UTC: %v %v", got.CreatedAt.Location(), got.UpdatedAt.Location())
	}
}

func TestListInstancesOrderAndDefault(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	empty, err := s.ListInstances(ctx)
	if err != nil {
		t.Fatalf("empty ListInstances: %v", err)
	}
	if empty == nil {
		t.Fatal("empty ListInstances returned nil, want empty slice")
	}
	if len(empty) != 0 {
		t.Fatalf("empty ListInstances = %d, want 0", len(empty))
	}

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	first, err := s.CreateInstance(ctx, "First")
	if err != nil {
		t.Fatalf("CreateInstance First: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	second, err := s.CreateInstance(ctx, "Second")
	if err != nil {
		t.Fatalf("CreateInstance Second: %v", err)
	}

	list, err := s.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListInstances = %d, want 3", len(list))
	}
	if list[0].ID != defaultID || !list[0].IsDefault {
		t.Fatalf("first instance = %+v, want default %q", list[0], defaultID)
	}
	if list[1].ID != first.ID || list[1].IsDefault {
		t.Fatalf("second instance = %+v, want non-default %q", list[1], first.ID)
	}
	if list[2].ID != second.ID || list[2].IsDefault {
		t.Fatalf("third instance = %+v, want non-default %q", list[2], second.ID)
	}
	if !list[1].CreatedAt.Before(list[2].CreatedAt) && !list[1].CreatedAt.Equal(list[2].CreatedAt) {
		t.Fatalf("unexpected date order: %v vs %v", list[1].CreatedAt, list[2].CreatedAt)
	}
}

func TestGetInstanceNotFound(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	_, err = s.GetInstance(ctx, "does-not-exist")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetInstance err=%v, want ErrNotFound", err)
	}
}

func TestDeleteInstance(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	defaultID, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	inst, err := s.CreateInstance(ctx, "Deletable")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	if err := s.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if _, err := s.GetInstance(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetInstance after delete err=%v, want ErrNotFound", err)
	}
	if err := s.DeleteInstance(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteInstance again err=%v, want ErrNotFound", err)
	}

	if err := s.DeleteInstance(ctx, defaultID); !errors.Is(err, ErrDefaultInstance) {
		t.Fatalf("DeleteInstance default err=%v, want ErrDefaultInstance", err)
	}
	got, err := s.GetInstance(ctx, defaultID)
	if err != nil {
		t.Fatalf("default should still exist: %v", err)
	}
	if !got.IsDefault || got.ID != defaultID {
		t.Fatalf("unexpected default: %+v", got)
	}
}

func TestUpdateInstanceStateValidationAndNotFound(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	inst, err := s.CreateInstance(ctx, "States")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	if err := s.UpdateInstanceState(ctx, inst.ID, "bogus"); err == nil {
		t.Fatal("UpdateInstanceState with invalid state should fail")
	}
	if err := s.UpdateInstanceState(ctx, inst.ID, ""); err == nil {
		t.Fatal("UpdateInstanceState with empty state should fail")
	}
	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if got.State != InstanceStateStopped {
		t.Fatalf("state changed with invalid update: %q", got.State)
	}

	if err := s.UpdateInstanceState(ctx, "does-not-exist", InstanceStateRunning); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateInstanceState missing err=%v, want ErrNotFound", err)
	}
	if err := s.UpdateInstanceContainer(ctx, "does-not-exist", "ctr-x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateInstanceContainer missing err=%v, want ErrNotFound", err)
	}
}

func TestInstanceUpdatesPersistAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stasis.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	inst, err := s.CreateInstance(ctx, "Persistent")
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	for _, state := range []string{
		InstanceStateStarting,
		InstanceStateRunning,
		InstanceStatePaused,
		InstanceStateStopping,
		InstanceStateStopped,
	} {
		if err := s.UpdateInstanceState(ctx, inst.ID, state); err != nil {
			t.Fatalf("UpdateInstanceState(%q): %v", state, err)
		}
		got, err := s.GetInstance(ctx, inst.ID)
		if err != nil {
			t.Fatalf("GetInstance after state %q: %v", state, err)
		}
		if got.State != state {
			t.Fatalf("State = %q, want %q", got.State, state)
		}
		if got.UpdatedAt.Before(inst.CreatedAt) {
			t.Fatalf("UpdatedAt %v before CreatedAt %v", got.UpdatedAt, inst.CreatedAt)
		}
	}

	if err := s.UpdateInstanceState(ctx, inst.ID, InstanceStateRunning); err != nil {
		t.Fatalf("final UpdateInstanceState: %v", err)
	}
	if err := s.UpdateInstanceContainer(ctx, inst.ID, "ctr-abc"); err != nil {
		t.Fatalf("UpdateInstanceContainer: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	defer s.Close()

	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance after reopen: %v", err)
	}
	if got.State != InstanceStateRunning {
		t.Fatalf("State after reopen = %q, want %q", got.State, InstanceStateRunning)
	}
	if got.ContainerID != "ctr-abc" {
		t.Fatalf("ContainerID after reopen = %q, want %q", got.ContainerID, "ctr-abc")
	}
	if got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("UpdatedAt %v before CreatedAt %v", got.UpdatedAt, got.CreatedAt)
	}

	// Clearing container_id must store NULL and read as an empty string.
	if err := s.UpdateInstanceContainer(ctx, inst.ID, ""); err != nil {
		t.Fatalf("empty UpdateInstanceContainer: %v", err)
	}
	var containerID *string
	if err := s.db.QueryRow(`SELECT container_id FROM instances WHERE id = ?`, inst.ID).Scan(&containerID); err != nil {
		t.Fatalf("read container_id: %v", err)
	}
	if containerID != nil {
		t.Fatalf("container_id = %q, want NULL", *containerID)
	}
	got, err = s.GetInstance(ctx, inst.ID)
	if err != nil {
		t.Fatalf("GetInstance after clearing container: %v", err)
	}
	if got.ContainerID != "" {
		t.Fatalf("ContainerID = %q, want empty", got.ContainerID)
	}
}

func TestCreateInstanceConcurrentUniqueIDs(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			inst, err := s.CreateInstance(ctx, "Concurrent")
			ids[i], errs[i] = inst.ID, err
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if !uuidV4Re.MatchString(ids[i]) {
			t.Fatalf("id is not UUID v4: %q", ids[i])
		}
		if seen[ids[i]] {
			t.Fatalf("duplicate id: %q", ids[i])
		}
		seen[ids[i]] = true
	}
	list, err := s.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(list) != n {
		t.Fatalf("ListInstances = %d, want %d", len(list), n)
	}
}
