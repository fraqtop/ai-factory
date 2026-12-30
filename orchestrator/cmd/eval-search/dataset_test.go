package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDataset(t *testing.T) {
	ds := validDataset()
	data, err := json.Marshal(ds)
	if err != nil {
		t.Fatalf("marshal dataset: %v", err)
	}
	filename := filepath.Join(t.TempDir(), "dataset.json")
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		t.Fatalf("write dataset: %v", err)
	}
	got, err := LoadDataset(filename)
	if err != nil {
		t.Fatalf("LoadDataset() error = %v", err)
	}
	if got.Name != ds.Name || got.Repo != ds.Repo || len(got.Tasks) != 1 {
		t.Errorf("LoadDataset() = %+v, want %+v", got, ds)
	}
}

func TestLoadDatasetErrors(t *testing.T) {
	if _, err := LoadDataset(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("LoadDataset() on missing file returned nil error")
	}
	filename := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(filename, []byte(`{"name":`), 0o600); err != nil {
		t.Fatalf("write dataset: %v", err)
	}
	if _, err := LoadDataset(filename); err == nil {
		t.Fatal("LoadDataset() on malformed JSON returned nil error")
	}
}

func TestDatasetValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Dataset)
		wantErr string
	}{
		{
			name:    "empty name",
			mutate:  func(d *Dataset) { d.Name = " " },
			wantErr: "dataset name is required",
		},
		{
			name:    "empty repo",
			mutate:  func(d *Dataset) { d.Repo = "" },
			wantErr: "repo is required",
		},
		{
			name:    "no tasks",
			mutate:  func(d *Dataset) { d.Tasks = nil },
			wantErr: "at least one task is required",
		},
		{
			name:    "empty task id",
			mutate:  func(d *Dataset) { d.Tasks[0].ID = " " },
			wantErr: "empty id",
		},
		{
			name:    "duplicate task id",
			mutate:  func(d *Dataset) { d.Tasks = append(d.Tasks, d.Tasks[0]) },
			wantErr: "duplicate task id",
		},
		{
			name:    "empty query",
			mutate:  func(d *Dataset) { d.Tasks[0].Query = "\t" },
			wantErr: "query is required",
		},
		{
			name:    "no expected files",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = nil },
			wantErr: "at least one expected file is required",
		},
		{
			name:    "empty expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{""} },
			wantErr: "expected file path is empty",
		},
		{
			name:    "whitespace expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{" a.go "} },
			wantErr: "surrounding whitespace",
		},
		{
			name:    "absolute expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{"/etc/passwd"} },
			wantErr: "must be repository-relative",
		},
		{
			name:    "backslash expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{`svc\a.go`} },
			wantErr: "contains a backslash",
		},
		{
			name:    "unclean expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{"./a.go"} },
			wantErr: "is not clean",
		},
		{
			name:    "duplicate expected file",
			mutate:  func(d *Dataset) { d.Tasks[0].ExpectedFiles = []string{"a.go", "a.go"} },
			wantErr: "duplicate expected file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := validDataset()
			tt.mutate(&ds)
			err := ds.Validate()
			if err == nil {
				t.Fatalf("Validate() returned nil error, want %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate() error = %q, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestGoldenDatasets(t *testing.T) {
	for _, name := range []string{"demo-issues.json", "demo-titles.json"} {
		t.Run(name, func(t *testing.T) {
			filename := filepath.Join("..", "..", "evals", "code-search", name)
			ds, err := LoadDataset(filename)
			if err != nil {
				t.Fatalf("LoadDataset(%s) error = %v", filename, err)
			}
			if ds.Repo != "demo" {
				t.Errorf("repo = %q, want demo", ds.Repo)
			}
			if len(ds.Tasks) == 0 {
				t.Error("dataset has no tasks")
			}
		})
	}
}

func validDataset() Dataset {
	return Dataset{
		Name: "test",
		Repo: "demo",
		Tasks: []Task{
			{
				ID:            "task-1",
				Query:         "find parseCursor",
				ExpectedFiles: []string{"order-service/internal/repository/order_repository.go"},
			},
		},
	}
}
