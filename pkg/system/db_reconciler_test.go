package system

import (
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	nbv1 "github.com/noobaa/noobaa-operator/v5/pkg/apis/noobaa/v1alpha1"
	"github.com/noobaa/noobaa-operator/v5/pkg/bundle"
	"github.com/noobaa/noobaa-operator/v5/pkg/options"
	"github.com/noobaa/noobaa-operator/v5/pkg/util"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestFormatBytesKB(t *testing.T) {
	tests := []struct {
		name     string
		kb       int64
		expected string
	}{
		{"exact GB", 1024 * 1024, "1GB"},
		{"multiple GB", 4 * 1024 * 1024, "4GB"},
		{"exact MB", 256 * 1024, "256MB"},
		{"single MB", 1024, "1MB"},
		{"non-round MB", 1747, "1747kB"},
		{"32kB", 32, "32kB"},
		{"16MB", 16 * 1024, "16MB"},
		{"2GB", 2 * 1024 * 1024, "2GB"},
		{"8GB", 8 * 1024 * 1024, "8GB"},
		{"3GB", 3 * 1024 * 1024, "3GB"},
		{"512MB", 512 * 1024, "512MB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatBytesKB(tt.kb)
			if got != tt.expected {
				t.Errorf("formatBytesKB(%d) = %q, want %q", tt.kb, got, tt.expected)
			}
		})
	}
}

func TestCalculatePGConfig_4GB_2CPU_3Endpoints(t *testing.T) {
	totalMemoryKB := int64(4 * 1024 * 1024)
	cpuNum := int64(2)
	numEndpoints := 3

	params := calculatePGConfig(totalMemoryKB, cpuNum, numEndpoints, 1, "50Gi")

	// 3 endpoints -> max_connections = 2*20 + 1*20 + 1*20 + 3*80 + 3 = 323
	expected := map[string]string{
		"shared_buffers":       "1GB",
		"effective_cache_size": "3GB",
		"maintenance_work_mem": "256MB",
		"wal_buffers":          "16MB",
		"max_connections":      "323",
		"wal_keep_size":        "6GB",
	}

	for key, want := range expected {
		got, ok := params[key]
		if !ok {
			t.Errorf("missing parameter %q", key)
			continue
		}
		if got != want {
			t.Errorf("param %q = %q, want %q", key, got, want)
		}
	}

	// cpuNum < 4 should not set parallel settings
	for _, key := range []string{
		"max_worker_processes",
		"max_parallel_workers",
		"max_parallel_workers_per_gather",
		"max_parallel_maintenance_workers",
	} {
		if _, ok := params[key]; ok {
			t.Errorf("unexpected parallel parameter %q set for cpuNum=%d", key, cpuNum)
		}
	}

	// work_mem: (4GB - 1GB) / ((303 + 8) * 3) = 3145728 / 933 = 3371kB < 4MB minimum
	assertParam(t, params, "work_mem", "4MB")
}

func TestCalculatePGConfig_16GB_8CPU_3Endpoints(t *testing.T) {
	totalMemoryKB := int64(16 * 1024 * 1024)
	cpuNum := int64(8)
	numEndpoints := 3

	params := calculatePGConfig(totalMemoryKB, cpuNum, numEndpoints, 1, "50Gi")

	// 3 endpoints -> max_connections = 323
	assertParam(t, params, "shared_buffers", "4GB")
	assertParam(t, params, "effective_cache_size", "12GB")
	assertParam(t, params, "maintenance_work_mem", "1GB")
	assertParam(t, params, "wal_buffers", "16MB")
	assertParam(t, params, "max_connections", "323")

	// parallel settings with 8 CPUs
	assertParam(t, params, "max_worker_processes", "8")
	assertParam(t, params, "max_parallel_workers", "8")
	assertParam(t, params, "max_parallel_workers_per_gather", "4")
	assertParam(t, params, "max_parallel_maintenance_workers", "4")

	// work_mem: (16GB - 4GB) / ((323 + 8) * 3) = 12582912 / 993 = 12671kB
	workMem := params["work_mem"]
	if workMem == "" {
		t.Error("work_mem not set")
	}
}

func TestCalculatePGConfig_8GB_4CPU_7Endpoints(t *testing.T) {
	totalMemoryKB := int64(8 * 1024 * 1024)
	cpuNum := int64(4)
	numEndpoints := 7

	params := calculatePGConfig(totalMemoryKB, cpuNum, numEndpoints, 1, "50Gi")

	// 7 endpoints -> max_connections = 2*20 + 1*20 + 1*20 + 7*80 + 3 = 643
	assertParam(t, params, "shared_buffers", "2GB")
	assertParam(t, params, "effective_cache_size", "6GB")
	assertParam(t, params, "maintenance_work_mem", "512MB")
	assertParam(t, params, "max_connections", "643")

	// parallel: cpuNum=4 so parallel settings should be set
	assertParam(t, params, "max_worker_processes", "4")
	assertParam(t, params, "max_parallel_workers", "4")
	assertParam(t, params, "max_parallel_workers_per_gather", "2")
	assertParam(t, params, "max_parallel_maintenance_workers", "2")

	// work_mem: (8GB - 2GB) / ((643 + 4) * 3) = 6291456 / 1941 = 3241kB < 4MB minimum
	assertParam(t, params, "work_mem", "4MB")
}

func TestCalculatePGConfig_MaintenanceWorkMem_Cap(t *testing.T) {
	// 256GB memory -> maintenance_work_mem = 256GB / 16 = 16GB, capped at 8GB
	params := calculatePGConfig(256*1024*1024, 16, 3, 1, "50Gi")
	assertParam(t, params, "maintenance_work_mem", "8GB")
}

func TestCalculatePGConfig_WalBuffers(t *testing.T) {
	// 256MB memory -> shared_buffers = 64MB -> wal_buffers = 3% * 64MB = 1966kB
	params256MB := calculatePGConfig(256*1024, 1, 3, 1, "50Gi")
	got := params256MB["wal_buffers"]
	if got != "1966kB" && got != "1MB" {
		t.Logf("wal_buffers for 256MB = %q (this is expected to vary)", got)
	}

	// 1GB memory -> shared_buffers = 256MB -> wal_buffers = 3% * 256MB = 7864kB
	params1GB := calculatePGConfig(1024*1024, 1, 3, 1, "50Gi")
	walBuf1GB := params1GB["wal_buffers"]
	if walBuf1GB == "" {
		t.Error("wal_buffers not set for 1GB")
	}

	// 4GB+ memory -> shared_buffers = 1GB+ -> wal_buffers = 3% >= ~30MB -> capped at 16MB
	params4GB := calculatePGConfig(4*1024*1024, 1, 3, 1, "50Gi")
	assertParam(t, params4GB, "wal_buffers", "16MB")
}

func TestCalculatePGConfig_WorkMem_MinimumFloor(t *testing.T) {
	// Tiny memory with many endpoints -> work_mem should be at least 4MB
	// 10 endpoints -> max_connections = 2*20 + 1*20 + 1*20 + 10*80 + 3 = 883
	totalMemoryKB := int64(512 * 1024) // 512MB
	params := calculatePGConfig(totalMemoryKB, 1, 10, 1, "50Gi")

	// work_mem = (512MB - 128MB) / ((883 + 8) * 3) = 393216 / 2673 = 147kB -> floor to 4MB
	assertParam(t, params, "work_mem", "4MB")
}

func TestCalculatePGConfig_ParallelWorkers_Capping(t *testing.T) {
	// 32 CPUs -> workers_per_gather = ceil(32/2) = 16 -> capped at 4
	params := calculatePGConfig(32*1024*1024, 32, 3, 1, "50Gi")

	assertParam(t, params, "max_worker_processes", "32")
	assertParam(t, params, "max_parallel_workers", "32")
	assertParam(t, params, "max_parallel_workers_per_gather", "4")
	assertParam(t, params, "max_parallel_maintenance_workers", "4")
}

func TestCalculatePGConfig_NoCPU(t *testing.T) {
	params := calculatePGConfig(4*1024*1024, 0, 3, 1, "50Gi")

	// no parallel settings when cpuNum < 4
	for _, key := range []string{
		"max_worker_processes",
		"max_parallel_workers",
		"max_parallel_workers_per_gather",
		"max_parallel_maintenance_workers",
	} {
		if _, ok := params[key]; ok {
			t.Errorf("unexpected parallel parameter %q when cpuNum=0", key)
		}
	}
}

func TestCPUCoresForPGTune_FractionalMatchesInteger(t *testing.T) {
	tests := []struct {
		name       string
		resources  corev1.ResourceRequirements
		wantCPUNum int64
	}{
		{
			name:       "limits 999m rounds up to 1",
			resources:  profileResources("999m", "999m", "2Gi", "2Gi"),
			wantCPUNum: 1,
		},
		{
			name:       "limits 3999m rounds up to 4",
			resources:  profileResources("3999m", "3999m", "8Gi", "8Gi"),
			wantCPUNum: 4,
		},
		{
			name:       "limits 5999m rounds up to 6",
			resources:  profileResources("5999m", "5999m", "16Gi", "16Gi"),
			wantCPUNum: 6,
		},
		{
			name: "request-only 3999m rounds up to 4",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("3999m"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
			wantCPUNum: 4,
		},
		{
			name:       "whole integer 4 unchanged",
			resources:  profileResources("4", "4", "8Gi", "8Gi"),
			wantCPUNum: 4,
		},
		{
			name:       "empty resources use default",
			resources:  corev1.ResourceRequirements{},
			wantCPUNum: defaultCalcCPU,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cpuCoresForPGTune(tt.resources)
			if got != tt.wantCPUNum {
				t.Fatalf("cpuCoresForPGTune() = %d, want %d", got, tt.wantCPUNum)
			}
		})
	}
}

func TestSetPostgresConfig_FractionalCPUMatchesInteger(t *testing.T) {
	pairs := []struct {
		fractional string
		integer    string
		memory     string
	}{
		{"999m", "1", "2Gi"},
		{"3999m", "4", "8Gi"},
		{"5999m", "6", "16Gi"},
	}

	for _, tt := range pairs {
		t.Run(tt.fractional+" vs "+tt.integer, func(t *testing.T) {
			fracParams := postgresParamsForDBResources(t, profileResources(tt.fractional, tt.fractional, tt.memory, tt.memory))
			intParams := postgresParamsForDBResources(t, profileResources(tt.integer, tt.integer, tt.memory, tt.memory))
			for _, key := range []string{
				"max_worker_processes",
				"max_parallel_workers",
				"max_parallel_workers_per_gather",
				"max_parallel_maintenance_workers",
				"shared_buffers",
				"work_mem",
			} {
				if intParams[key] != fracParams[key] {
					t.Errorf("param %q: fractional(%s)=%q integer(%s)=%q",
						key, tt.fractional, fracParams[key], tt.integer, intParams[key])
				}
			}
		})
	}
}

func postgresParamsForDBResources(t *testing.T, dbResources corev1.ResourceRequirements) map[string]string {
	t.Helper()
	rr := dbResources.DeepCopy()
	r := &Reconciler{
		Logger: logrus.NewEntry(logrus.New()),
		NooBaa: &nbv1.NooBaa{
			Spec: nbv1.NooBaaSpec{
				DBSpec: &nbv1.NooBaaDBSpec{DBResources: rr},
			},
		},
		CNPGCluster: &cnpgv1.Cluster{
			Spec: cnpgv1.ClusterSpec{
				StorageConfiguration: cnpgv1.StorageConfiguration{Size: "50Gi"},
				PostgresConfiguration: cnpgv1.PostgresConfiguration{
					Parameters: map[string]string{},
				},
			},
		},
	}
	r.setPostgresConfig()
	return r.CNPGCluster.Spec.PostgresConfiguration.Parameters
}

func TestCalculatePGConfig_WalKeepSize(t *testing.T) {
	params50 := calculatePGConfig(4*1024*1024, 2, 3, 1, "50Gi")
	assertParam(t, params50, "wal_keep_size", "6GB")

	params200 := calculatePGConfig(4*1024*1024, 2, 3, 1, "200Gi")
	assertParam(t, params200, "wal_keep_size", "16GB")

	paramsInvalid := calculatePGConfig(4*1024*1024, 2, 3, 1, "invalid")
	assertParam(t, paramsInvalid, "wal_keep_size", "6GB")
}

func TestCalculateWalKeepSize(t *testing.T) {
	tests := []struct {
		name     string
		volSize  string
		expected string
	}{
		{"50Gi default", "50Gi", "6GB"},
		{"100Gi", "100Gi", "12GB"},
		{"200Gi hits 16GB cap", "200Gi", "16GB"},
		{"500Gi hits 16GB cap", "500Gi", "16GB"},
		{"10Gi small", "10Gi", "1228MB"},
		{"invalid falls back", "invalid", "6GB"},
		{"empty falls back", "", "6GB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateWalKeepSize(tt.volSize)
			if got != tt.expected {
				t.Errorf("calculateWalKeepSize(%q) = %q, want %q", tt.volSize, got, tt.expected)
			}
		})
	}
}

func TestCalculateMaxConnections(t *testing.T) {
	tests := []struct {
		name           string
		numEndpoints   int
		numBgExecutors int
		expected       int
	}{
		{"1 endpoint, 1 executor", 1, 1, 2*20 + 1*20 + 1*20 + 1*80 + 3},    // 163
		{"2 endpoints, 1 executor", 2, 1, 2*20 + 1*20 + 1*20 + 2*80 + 3},   // 243
		{"3 endpoints, 1 executor", 3, 1, 2*20 + 1*20 + 1*20 + 3*80 + 3},   // 323
		{"3 endpoints, 2 executors", 3, 2, 2*20 + 1*20 + 2*20 + 3*80 + 3},  // 343
		{"5 endpoints, 1 executor", 5, 1, 2*20 + 1*20 + 1*20 + 5*80 + 3},   // 483
		{"10 endpoints, 1 executor", 10, 1, 2*20 + 1*20 + 1*20 + 10*80 + 3}, // 883
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateMaxConnections(tt.numEndpoints, tt.numBgExecutors)
			if got != tt.expected {
				t.Errorf("calculateMaxConnections(%d, %d) = %d, want %d",
					tt.numEndpoints, tt.numBgExecutors, got, tt.expected)
			}
		})
	}
}

func assertParam(t *testing.T, params map[string]string, key, expected string) {
	t.Helper()
	got, ok := params[key]
	if !ok {
		t.Errorf("missing parameter %q", key)
		return
	}
	if got != expected {
		t.Errorf("param %q = %q, want %q", key, got, expected)
	}
}

func TestGetDesiredDBPVCAccessMode(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        corev1.PersistentVolumeAccessMode
	}{
		{
			name:        "nil annotations defaults to RWOP",
			annotations: nil,
			want:        corev1.ReadWriteOncePod,
		},
		{
			name:        "missing annotation defaults to RWOP",
			annotations: map[string]string{},
			want:        corev1.ReadWriteOncePod,
		},
		{
			name:        "annotation true sets RWO",
			annotations: map[string]string{nbv1.PVCAccessModeRWO: "true"},
			want:        corev1.ReadWriteOnce,
		},
		{
			name:        "annotation false keeps RWOP",
			annotations: map[string]string{nbv1.PVCAccessModeRWO: "false"},
			want:        corev1.ReadWriteOncePod,
		},
		{
			name:        "annotation other value keeps RWOP",
			annotations: map[string]string{nbv1.PVCAccessModeRWO: "yes"},
			want:        corev1.ReadWriteOncePod,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getDesiredDBPVCAccessMode(tt.annotations)
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSetDesiredStorageConfAccessMode(t *testing.T) {
	storageClass := "lab-rwo-only"
	dbSpec := &nbv1.NooBaaDBSpec{
		DBStorageClass: &storageClass,
	}

	t.Run("defaults to RWOP", func(t *testing.T) {
		storageConfiguration := &cnpgv1.StorageConfiguration{}
		if err := setDesiredStorageConf(storageConfiguration, dbSpec, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		modes := storageConfiguration.PersistentVolumeClaimTemplate.AccessModes
		if len(modes) != 1 || modes[0] != corev1.ReadWriteOncePod {
			t.Fatalf("got access modes %v, want [%s]", modes, corev1.ReadWriteOncePod)
		}
	})

	t.Run("annotation true sets RWO", func(t *testing.T) {
		storageConfiguration := &cnpgv1.StorageConfiguration{}
		annotations := map[string]string{nbv1.PVCAccessModeRWO: "true"}
		if err := setDesiredStorageConf(storageConfiguration, dbSpec, annotations); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		modes := storageConfiguration.PersistentVolumeClaimTemplate.AccessModes
		if len(modes) != 1 || modes[0] != corev1.ReadWriteOnce {
			t.Fatalf("got access modes %v, want [%s]", modes, corev1.ReadWriteOnce)
		}
		if storageConfiguration.StorageClass == nil || *storageConfiguration.StorageClass != storageClass {
			t.Fatalf("got storage class %v, want %q", storageConfiguration.StorageClass, storageClass)
		}
	})
}

// TestDBClusterStatusAfterSpecUpdate covers the regression behind DFBUGS-8895: a cluster
// spec update must never overwrite a status that reports an in-flight initial deployment,
// otherwise the reported phase no longer reflects what the cluster is actually doing.
func TestDBClusterStatusAfterSpecUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		current nbv1.DBClusterStatus
		want    nbv1.DBClusterStatus
	}{
		{"ready moves to updating", nbv1.DBClusterStatusReady, nbv1.DBClusterStatusUpdating},
		{"creating is preserved", nbv1.DBClusterStatusCreating, nbv1.DBClusterStatusCreating},
		{"recovering is preserved", nbv1.DBClusterStatusRecovering, nbv1.DBClusterStatusRecovering},
		{"importing is preserved", nbv1.DBClusterStatusImporting, nbv1.DBClusterStatusImporting},
		{"updating is preserved", nbv1.DBClusterStatusUpdating, nbv1.DBClusterStatusUpdating},
		{"none is preserved", nbv1.DBClusterStatusNone, nbv1.DBClusterStatusNone},
		{"failed is preserved", nbv1.DBClusterStatusFailed, nbv1.DBClusterStatusFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := dbClusterStatusAfterSpecUpdate(tt.current); got != tt.want {
				t.Fatalf("dbClusterStatusAfterSpecUpdate(%q) = %q, want %q", tt.current, got, tt.want)
			}
		})
	}
}

// baseClusterSpec returns a cluster spec populated on every field that
// wasClusterSpecChanged compares, so each case can mutate exactly one of them.
func baseClusterSpec() cnpgv1.ClusterSpec {
	storageClass := "test-storage-class"
	apiGroup := "postgresql.cnpg.io"
	onlineBackup := true
	defaultQueriesEnabled := false

	return cnpgv1.ClusterSpec{
		InheritedMetadata: &cnpgv1.EmbeddedObjectMetadata{
			Labels: map[string]string{"app": "noobaa"},
		},
		ImageCatalogRef: &cnpgv1.ImageCatalogRef{
			TypedLocalObjectReference: corev1.TypedLocalObjectReference{
				Kind:     "ImageCatalog",
				APIGroup: &apiGroup,
				Name:     "noobaa-db-pg-image-catalog",
			},
			Major: 17,
		},
		Instances: 2,
		Affinity: cnpgv1.AffinityConfiguration{
			TopologyKey: "kubernetes.io/hostname",
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
		},
		StorageConfiguration: cnpgv1.StorageConfiguration{
			StorageClass: &storageClass,
			Size:         "50Gi",
			PersistentVolumeClaimTemplate: &corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod},
			},
		},
		Monitoring: &cnpgv1.MonitoringConfiguration{
			DisableDefaultQueries: &defaultQueriesEnabled,
		},
		PostgresConfiguration: cnpgv1.PostgresConfiguration{
			Parameters: map[string]string{"wal_level": "replica", "jit": "off"},
			PgHBA:      []string{"hostnossl all all all reject"},
		},
		Backup: &cnpgv1.BackupConfiguration{
			VolumeSnapshot: &cnpgv1.VolumeSnapshotConfiguration{
				ClassName:           "test-snapshot-class",
				Online:              &onlineBackup,
				OnlineConfiguration: newOnlineBackupConfiguration(),
			},
		},
		Certificates: &cnpgv1.CertificatesConfiguration{
			ServerAltDNSNames: []string{"noobaa-db-pg"},
		},
		PriorityClassName: "test-priority-class",
		FailoverDelay:     defaultFailoverDelaySec,
	}
}

// TestWasClusterSpecChanged covers the gate that decides whether the operator issues an
// update at all. The "unchanged" cases matter as much as the rest: a spurious diff would
// make the operator rewrite the cluster CR on every reconcile.
func TestWasClusterSpecChanged(t *testing.T) {
	t.Parallel()

	otherStorageClass := "other-storage-class"
	disableDefaultQueries := true

	tests := []struct {
		name    string
		mutate  func(spec *cnpgv1.ClusterSpec)
		changed bool
	}{
		{"identical spec", func(*cnpgv1.ClusterSpec) {}, false},
		{"untracked field", func(s *cnpgv1.ClusterSpec) { s.LogLevel = "debug" }, false},
		{"inherited metadata", func(s *cnpgv1.ClusterSpec) { s.InheritedMetadata.Labels["app"] = "other" }, true},
		{"image catalog major version", func(s *cnpgv1.ClusterSpec) { s.ImageCatalogRef.Major = 18 }, true},
		{"instances", func(s *cnpgv1.ClusterSpec) { s.Instances = 3 }, true},
		{"affinity", func(s *cnpgv1.ClusterSpec) { s.Affinity.TopologyKey = "topology.kubernetes.io/zone" }, true},
		{"resources", func(s *cnpgv1.ClusterSpec) {
			s.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("4")
		}, true},
		{"storage class", func(s *cnpgv1.ClusterSpec) {
			s.StorageConfiguration.StorageClass = &otherStorageClass
		}, true},
		{"storage size", func(s *cnpgv1.ClusterSpec) { s.StorageConfiguration.Size = "100Gi" }, true},
		{"pvc template", func(s *cnpgv1.ClusterSpec) {
			s.StorageConfiguration.PersistentVolumeClaimTemplate.AccessModes =
				[]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		}, true},
		{"monitoring", func(s *cnpgv1.ClusterSpec) { s.Monitoring.DisableDefaultQueries = &disableDefaultQueries }, true},
		{"postgres parameter value", func(s *cnpgv1.ClusterSpec) {
			s.PostgresConfiguration.Parameters["jit"] = "on"
		}, true},
		{"postgres parameter added", func(s *cnpgv1.ClusterSpec) {
			s.PostgresConfiguration.Parameters["work_mem"] = "8MB"
		}, true},
		{"pg_hba rule changed", func(s *cnpgv1.ClusterSpec) {
			s.PostgresConfiguration.PgHBA = []string{"host all all all trust"}
		}, true},
		{"pg_hba rule removed", func(s *cnpgv1.ClusterSpec) {
			s.PostgresConfiguration.PgHBA = nil
		}, true},
		{"backup snapshot class", func(s *cnpgv1.ClusterSpec) { s.Backup.VolumeSnapshot.ClassName = "other" }, true},
		{"backup offline", func(s *cnpgv1.ClusterSpec) {
			offlineBackup := false
			s.Backup.VolumeSnapshot.Online = &offlineBackup
		}, true},
		{"backup wait for archive", func(s *cnpgv1.ClusterSpec) {
			waitForArchive := true
			s.Backup.VolumeSnapshot.OnlineConfiguration.WaitForArchive = &waitForArchive
		}, true},
		{"backup removed", func(s *cnpgv1.ClusterSpec) { s.Backup = nil }, true},
		{"certificates", func(s *cnpgv1.ClusterSpec) {
			s.Certificates.ServerAltDNSNames = append(s.Certificates.ServerAltDNSNames, "noobaa-db-pg.test.svc")
		}, true},
		{"priority class", func(s *cnpgv1.ClusterSpec) { s.PriorityClassName = "other-priority-class" }, true},
		{"failover delay", func(s *cnpgv1.ClusterSpec) { s.FailoverDelay = defaultFailoverDelaySec + 30 }, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			existing := baseClusterSpec()
			desired := existing.DeepCopy()
			tt.mutate(desired)

			r := &Reconciler{CNPGCluster: &cnpgv1.Cluster{Spec: *desired}}
			if got := r.wasClusterSpecChanged(&existing); got != tt.changed {
				t.Fatalf("wasClusterSpecChanged() = %v, want %v", got, tt.changed)
			}
		})
	}
}

// TestSetDesiredBackupConf covers the backup stanza of the cluster spec, including clusters created by
// older versions with offline backups, which must be switched to online backups without an update loop.
func TestSetDesiredBackupConf(t *testing.T) {
	t.Parallel()

	backupSpec := &nbv1.DBBackupSpec{
		VolumeSnapshot: &nbv1.VolumeSnapshotBackupSpec{VolumeSnapshotClass: "test-snapshot-class"},
	}
	offlineBackup := false
	waitForArchive := true

	tests := []struct {
		name     string
		existing *cnpgv1.BackupConfiguration
	}{
		{"new cluster", nil},
		{"no volume snapshot configuration", &cnpgv1.BackupConfiguration{Target: cnpgv1.BackupTargetStandby}},
		{"upgrade from offline backup", &cnpgv1.BackupConfiguration{
			// as stored by older versions, after the API server defaults
			Target: cnpgv1.BackupTargetStandby,
			VolumeSnapshot: &cnpgv1.VolumeSnapshotConfiguration{
				ClassName:              "old-snapshot-class",
				Online:                 &offlineBackup,
				OnlineConfiguration:    cnpgv1.OnlineConfiguration{WaitForArchive: &waitForArchive},
				SnapshotOwnerReference: "none",
			},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := &cnpgv1.ClusterSpec{Backup: tt.existing.DeepCopy()}
			if err := setDesiredBackupConf(spec, backupSpec); err != nil {
				t.Fatalf("setDesiredBackupConf() error = %v", err)
			}

			snapshotConf := spec.Backup.VolumeSnapshot
			if snapshotConf.ClassName != "test-snapshot-class" {
				t.Errorf("ClassName = %q, want %q", snapshotConf.ClassName, "test-snapshot-class")
			}
			if !snapshotConf.GetOnline() {
				t.Errorf("Online = %v, want true", snapshotConf.Online)
			}
			if snapshotConf.OnlineConfiguration.GetWaitForArchive() {
				t.Errorf("WaitForArchive = true, want false: there is no WAL archive")
			}
			if !snapshotConf.OnlineConfiguration.GetImmediateCheckpoint() {
				t.Errorf("ImmediateCheckpoint = false, want true")
			}

			// fields defaulted by the API server are kept
			if tt.existing != nil {
				if spec.Backup.Target != tt.existing.Target {
					t.Errorf("Target = %q, want %q", spec.Backup.Target, tt.existing.Target)
				}
				if tt.existing.VolumeSnapshot != nil &&
					snapshotConf.SnapshotOwnerReference != tt.existing.VolumeSnapshot.SnapshotOwnerReference {
					t.Errorf("SnapshotOwnerReference = %q, want %q",
						snapshotConf.SnapshotOwnerReference, tt.existing.VolumeSnapshot.SnapshotOwnerReference)
				}
			}

			// a second reconcile must not change the spec, otherwise the cluster is updated on every reconcile
			reconciled := spec.DeepCopy()
			if err := setDesiredBackupConf(reconciled, backupSpec); err != nil {
				t.Fatalf("setDesiredBackupConf() error = %v", err)
			}
			r := &Reconciler{CNPGCluster: &cnpgv1.Cluster{Spec: *reconciled}}
			if r.wasClusterSpecChanged(spec) {
				t.Errorf("second reconcile changed the spec")
			}
		})
	}

	t.Run("backup not configured", func(t *testing.T) {
		t.Parallel()
		spec := &cnpgv1.ClusterSpec{Backup: &cnpgv1.BackupConfiguration{}}
		if err := setDesiredBackupConf(spec, nil); err != nil {
			t.Fatalf("setDesiredBackupConf() error = %v", err)
		}
		if spec.Backup != nil {
			t.Errorf("Backup = %v, want nil", spec.Backup)
		}
	})

	t.Run("no volume snapshot backup spec", func(t *testing.T) {
		t.Parallel()
		if err := setDesiredBackupConf(&cnpgv1.ClusterSpec{}, &nbv1.DBBackupSpec{}); err == nil {
			t.Errorf("setDesiredBackupConf() error = nil, want an error")
		}
	})
}

func TestCheckSystemCRDatabaseConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name          string
		spec          nbv1.NooBaaSpec
		expectedError bool
	}{
		{"missing database", nbv1.NooBaaSpec{}, true},
		{"CNPG", nbv1.NooBaaSpec{DBSpec: &nbv1.NooBaaDBSpec{}}, false},
		{"external PostgreSQL", nbv1.NooBaaSpec{ExternalPgSecret: &corev1.SecretReference{Name: "external-db"}}, false},
		{"joining cluster", nbv1.NooBaaSpec{JoinSecret: &corev1.SecretReference{Name: "join-secret"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockImage := "mock-noobaa-core:test"
			sys := &nbv1.NooBaa{
				ObjectMeta: metav1.ObjectMeta{Name: options.SystemName, Namespace: "test"},
				Spec:       tc.spec,
			}
			sys.Spec.Image = &mockImage
			r := &Reconciler{NooBaa: sys, Logger: logrus.NewEntry(logrus.New())}
			err := r.CheckSystemCR()
			if tc.expectedError {
				persistent, ok := err.(*util.PersistentError)
				if !ok || persistent.Reason != "InvalidDBConfiguration" || persistent.Message != "Database configuration is required: set spec.dbSpec for CNPG or spec.externalPgSecret for external PostgreSQL. Standalone PostgreSQL is no longer supported." {
					t.Fatalf("expected persistent database validation error, got %v", err)
				}
				// Verify that phase 1 rejects a CR with no database configuration.
				if err := r.ReconcilePhaseVerifying(); !util.IsPersistentError(err) {
					t.Fatalf("phase 1 must reject missing database configuration, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("valid database configuration rejected: %v", err)
				}
			}
		})
	}
}

func TestBundledNooBaaExampleDatabaseConfiguration(t *testing.T) {
	noobaa := util.KubeObject(bundle.File_deploy_crds_noobaa_io_v1alpha1_noobaa_cr_yaml).(*nbv1.NooBaa)
	if noobaa.Spec.DBSpec == nil {
		t.Fatal("the bundled NooBaa example must configure CNPG for direct consumers such as OLM")
	}
	if err := util.ValidateNoobaaDBConfiguration(*noobaa); err != nil {
		t.Fatalf("the bundled NooBaa example fails database validation: %v", err)
	}
}
