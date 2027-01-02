package storage

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dreitier/backmon/metrics"
)

const testDefinitions = `---
directories:
  backups:
    alias: my-backups
    defaults:
      schedule: 0 2 * * *
      retention-count: 10
      retention-age: 7d
    files:
      dump-%Y%M%D.sql:
        alias: pgdump
        sort: interpolation
`

// useLocalDisk registers the local disk of the test configuration (see TestMain) with the given files
// (path relative to the disk root -> content) and returns the name of the disk
func useLocalDisk(t *testing.T, files map[string]string) string {
	t.Helper()

	if err := os.RemoveAll(testDiskRoot); err != nil {
		t.Fatal(err)
	}

	for name, content := range files {
		path := filepath.Join(testDiskRoot, name)

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.MkdirAll(testDiskRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	withClients(t, map[string]*clientData{})
	InitializeConfiguration()

	// the metrics of a disk are registered globally, so they must not outlive the test
	registered := clients
	t.Cleanup(func() {
		for _, client := range registered {
			client.dropAllDisks()
		}
	})

	return testDiskRoot
}

func onlyDisk(t *testing.T) *DiskData {
	t.Helper()

	disks := GetDisks()
	if len(disks) != 1 {
		t.Fatalf("got %d disks, want 1", len(disks))
	}

	return disks[0]
}

func TestInitializeConfiguration_registersConfiguredEnvironments(t *testing.T) {
	useLocalDisk(t, nil)

	client, exists := clients["local"]
	if !exists {
		t.Fatalf("environment 'local' is not registered, got %v", clients)
	}

	if client.DefinitionFilename != "backup_definitions.yaml" || client.Client == nil {
		t.Errorf("unexpected client data: %+v", client)
	}

	if len(GetDisks()) != 0 {
		t.Error("disks must only be discovered by UpdateDiskInfo")
	}
}

func TestUpdateDiskInfo_scansFilesOfLocalDisk(t *testing.T) {
	diskName := useLocalDisk(t, map[string]string{
		"backup_definitions.yaml":   testDefinitions,
		"backups/dump-20220715.sql": "old",
		"backups/dump-20220718.sql": "newest",
		"backups/dump-20220716.sql": "older",
		"backups/unrelated.txt":     "ignored",
	})

	UpdateDiskInfo()

	disk := onlyDisk(t)
	if disk.Name != diskName {
		t.Errorf("disk name = %q, want %q", disk.Name, diskName)
	}

	if disk.Definition == nil || len(disk.Definition.Directories) != 1 {
		t.Fatalf("definitions have not been parsed: %+v", disk.Definition)
	}

	groups := GetFilenames(diskName, "my-backups", "pgdump")
	if len(groups) != 1 {
		t.Fatalf("got groups %v, want exactly one", groups)
	}

	latest := disk.groups[0][groups[0]][0]
	if latest == nil || latest.Name != "dump-20220718.sql" {
		t.Errorf("latest file = %+v, want dump-20220718.sql", latest)
	}

	if GetFilenames(diskName, "my-backups", "unknown") != nil {
		t.Error("expected no groups for an unknown file")
	}
}

func TestUpdateDiskInfo_keepsUnchangedDefinitions(t *testing.T) {
	useLocalDisk(t, map[string]string{
		"backup_definitions.yaml":   testDefinitions,
		"backups/dump-20220715.sql": "data",
	})

	UpdateDiskInfo()
	first := onlyDisk(t).Definition

	UpdateDiskInfo()

	if second := onlyDisk(t).Definition; first == nil || second != first {
		t.Error("unchanged definitions must not be parsed again")
	}
}

func TestUpdateDiskInfo_picksUpNewFiles(t *testing.T) {
	diskName := useLocalDisk(t, map[string]string{
		"backup_definitions.yaml":   testDefinitions,
		"backups/dump-20220715.sql": "data",
	})

	UpdateDiskInfo()

	newFile := filepath.Join(diskName, "backups", "dump-20220801.sql")
	if err := os.WriteFile(newFile, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	UpdateDiskInfo()

	disk := onlyDisk(t)
	groups := GetFilenames(diskName, "my-backups", "pgdump")

	if len(groups) != 1 {
		t.Fatalf("got groups %v, want exactly one", groups)
	}

	if latest := disk.groups[0][groups[0]][0]; latest == nil || latest.Name != "dump-20220801.sql" {
		t.Errorf("latest file = %+v, want dump-20220801.sql", latest)
	}
}

func TestUpdateDiskInfo_diskWithoutDefinitions(t *testing.T) {
	useLocalDisk(t, map[string]string{"backups/dump-20220715.sql": "data"})

	UpdateDiskInfo()

	if disk := onlyDisk(t); disk.Definition != nil {
		t.Errorf("expected no definitions, got %+v", disk.Definition)
	}
}

func TestUpdateDiskInfo_diskWithInvalidDefinitions(t *testing.T) {
	useLocalDisk(t, map[string]string{"backup_definitions.yaml": "directories: [this is not a map"})

	UpdateDiskInfo()

	if disk := onlyDisk(t); disk.Definition != nil {
		t.Errorf("expected no definitions, got %+v", disk.Definition)
	}
}

func TestUpdateDiskInfo_ignoresDiskWithBackmonignore(t *testing.T) {
	useLocalDisk(t, map[string]string{
		"backup_definitions.yaml": testDefinitions,
		".backmonignore":          "",
	})

	UpdateDiskInfo()

	if disks := GetDisks(); len(disks) != 0 {
		t.Errorf("got %d disks, want the disk to be ignored", len(disks))
	}
}

func TestUpdateDiskInfo_dropsDiskWhichAppearsInBackmonignoreLater(t *testing.T) {
	diskName := useLocalDisk(t, map[string]string{"backup_definitions.yaml": testDefinitions})

	UpdateDiskInfo()
	onlyDisk(t)

	if err := os.WriteFile(filepath.Join(diskName, ".backmonignore"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	UpdateDiskInfo()

	if disks := GetDisks(); len(disks) != 0 {
		t.Errorf("got %d disks, want the disk to be dropped", len(disks))
	}
}

func TestUpdateDiskInfo_dropsDisksRemovedOnTheClient(t *testing.T) {
	// mockClient reports no disks at all
	client := &clientData{
		Client: &mockClient{},
		Disks:  map[string]*DiskData{"gone": {Name: "gone", metrics: metrics.NewDisk("gone")}},
	}
	withClients(t, map[string]*clientData{"env": client})

	UpdateDiskInfo()

	if len(client.Disks) != 0 {
		t.Errorf("got disks %v, want the removed disk to be dropped", client.Disks)
	}
}

// youngCount scrapes the metrics endpoint and returns the
// backmon_backup_file_young_count value for the given file label
func youngCount(t *testing.T, file string) float64 {
	t.Helper()

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics endpoint returned %d", recorder.Code)
	}

	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		if !strings.HasPrefix(line, "backmon_backup_file_young_count{") ||
			!strings.Contains(line, fmt.Sprintf("file=%q", file)) {
			continue
		}

		value, err := strconv.ParseFloat(strings.TrimSpace(line[strings.LastIndex(line, " ")+1:]), 64)
		if err != nil {
			t.Fatalf("cannot parse metric line %q: %v", line, err)
		}

		return value
	}

	t.Fatalf("no backmon_backup_file_young_count metric for file %q in:\n%s", file, recorder.Body.String())
	return 0
}

// TestUpdateDiskInfo_youngCountWithRetentionAge is a regression test for
// https://github.com/dreitier/backmon/issues/21, where
// backmon_backup_file_young_count reported 0 for every file group although
// retention-age was configured. It uses the definitions from the report
// (wrapped in the directories key the snippet omits) on a local disk.
func TestUpdateDiskInfo_youngCountWithRetentionAge(t *testing.T) {
	now := time.Now().UTC()
	today := now.Format("20060102")
	yesterday := now.AddDate(0, 0, -1).Format("20060102")
	thirtyDaysAgo := now.AddDate(0, 0, -30).Format("20060102")

	useLocalDisk(t, map[string]string{
		"backup_definitions.yaml": `---
directories:
  './pfsense-backup':
    defaults:
      schedule: 05 04 * * *
      purge: false
    files:
      '%Y%M%D-config.xml':
        alias: pfSense
        retention-count: 14
        retention-age: 14d
  './freeipa-backup/{{date}}':
    fuse:
      - 'date'
    defaults:
      schedule: 30 21 * * *
      purge: false
    files:
      'header':
        retention-count: 14
        retention-age: 14d
      'ipa-full.tar':
        retention-count: 14
        retention-age: 14d
`,
		// the file dated today is younger than the retention age, the one
		// dated 30 days ago is not
		"pfsense-backup/" + today + "-config.xml":         "young",
		"pfsense-backup/" + thirtyDaysAgo + "-config.xml": "old",
		// files without a date in their name fall back to their
		// modification time; both header files were just written
		"freeipa-backup/" + today + "/header":       "young",
		"freeipa-backup/" + today + "/ipa-full.tar": "young",
		"freeipa-backup/" + yesterday + "/header":   "young",
	})

	UpdateDiskInfo()

	if got := youngCount(t, "pfSense"); got != 1 {
		t.Errorf("young_count for pfSense = %v, want 1 (only today's file)", got)
	}

	if got := youngCount(t, "header"); got != 2 {
		t.Errorf("young_count for header = %v, want 2 (both files just written)", got)
	}

	if got := youngCount(t, "ipa-full.tar"); got != 1 {
		t.Errorf("young_count for ipa-full.tar = %v, want 1", got)
	}
}
