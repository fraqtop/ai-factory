package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path"
	"strings"
)

// Dataset is a list of search tasks with expected repository-relative files.
type Dataset struct {
	Name  string `json:"name"`
	Repo  string `json:"repo"`
	Tasks []Task `json:"tasks"`
}

// Task is one query and the files a successful search is expected to surface.
type Task struct {
	ID            string   `json:"id"`
	Query         string   `json:"query"`
	ExpectedFiles []string `json:"expected_files"`
}

// LoadDataset reads and validates a dataset JSON file.
func LoadDataset(filename string) (Dataset, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return Dataset{}, fmt.Errorf("read dataset: %w", err)
	}
	var ds Dataset
	if err := json.Unmarshal(data, &ds); err != nil {
		return Dataset{}, fmt.Errorf("decode dataset %s: %w", filename, err)
	}
	if err := ds.Validate(); err != nil {
		return Dataset{}, err
	}
	return ds, nil
}

// Validate checks that the dataset has a name, a repository and at least one
// well-formed task with unique IDs and repository-relative expected file paths.
func (d Dataset) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("dataset name is required")
	}
	if strings.TrimSpace(d.Repo) == "" {
		return fmt.Errorf("dataset %q: repo is required", d.Name)
	}
	if len(d.Tasks) == 0 {
		return fmt.Errorf("dataset %q: at least one task is required", d.Name)
	}
	seenIDs := make(map[string]struct{}, len(d.Tasks))
	for i, task := range d.Tasks {
		id := strings.TrimSpace(task.ID)
		if id == "" {
			return fmt.Errorf("dataset %q: task %d has empty id", d.Name, i)
		}
		if _, ok := seenIDs[id]; ok {
			return fmt.Errorf("dataset %q: duplicate task id %q", d.Name, id)
		}
		seenIDs[id] = struct{}{}
		if strings.TrimSpace(task.Query) == "" {
			return fmt.Errorf("task %q: query is required", id)
		}
		if len(task.ExpectedFiles) == 0 {
			return fmt.Errorf("task %q: at least one expected file is required", id)
		}
		seenFiles := make(map[string]struct{}, len(task.ExpectedFiles))
		for _, file := range task.ExpectedFiles {
			if strings.TrimSpace(file) == "" {
				return fmt.Errorf("task %q: expected file path is empty", id)
			}
			if file != strings.TrimSpace(file) {
				return fmt.Errorf("task %q: expected file path %q has surrounding whitespace", id, file)
			}
			if path.IsAbs(file) {
				return fmt.Errorf("task %q: expected file path %q must be repository-relative", id, file)
			}
			if strings.Contains(file, "\\") {
				return fmt.Errorf("task %q: expected file path %q contains a backslash", id, file)
			}
			if path.Clean(file) != file {
				return fmt.Errorf("task %q: expected file path %q is not clean", id, file)
			}
			if _, ok := seenFiles[file]; ok {
				return fmt.Errorf("task %q: duplicate expected file %q", id, file)
			}
			seenFiles[file] = struct{}{}
		}
	}
	return nil
}
