package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"testing"

	roothelmify "github.com/danilonicioka/helmify"
	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v3"
)

func TestGenerateWizardChart_Single(t *testing.T) {
	params := WizardParams{
		ChartName: "test-single-app",
		GlobalConfig: map[string]string{
			"APP_ENV": "production",
		},
		Deployments: map[string]DeploymentParams{
			"test-single-app": {
				Replicas: intPtr(3),
				Image: ImageParams{
					Repository: "quay.io/my-org/my-app",
					Tag:        "v2.1.0",
				},
				Service: ServiceParams{
					Port: intPtr(9090),
				},
				Config: &ConfigParams{Env: map[string]string{"TZ": "America/Belem"}},
				Secrets: &ConfigParams{Env: map[string]string{"API_KEY": "12345"}},
				Route: RouteParams{
					Path: "/prefix",
					Default: SubRouteParams{
						Enabled: true,
						Host:    "default.host.com",
					},
					Internal: SubRouteParams{
						Enabled: true,
						Host:    "internal.host.com",
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)
	assert.NotEmpty(t, files)

	// Check if values.yaml was updated
	valuesBytes, ok := files["values.yaml"]
	assert.True(t, ok)
	valuesStr := string(valuesBytes)
	assert.Contains(t, valuesStr, "test-single-app:")
	assert.Contains(t, valuesStr, "replicas: 3")
	assert.Contains(t, valuesStr, "repository: quay.io/my-org/my-app")
	assert.Contains(t, valuesStr, "tag: v2.1.0")
	assert.Contains(t, valuesStr, "port: 9090")

	// Check if values-env.yaml contains operational overlay
	envBytes, ok := files["values-env.yaml"]
	assert.True(t, ok)
	envStr := string(envBytes)
	assert.Contains(t, envStr, "TZ: America/Belem")
	assert.Contains(t, envStr, "API_KEY:")
	assert.Contains(t, envStr, "path: /prefix")
	assert.Contains(t, envStr, "default.host.com")
	assert.Contains(t, envStr, "internal.host.com")
	assert.Contains(t, envStr, "APP_ENV: production")
	assert.Contains(t, envStr, "fullnameOverride: test-single-app")
	assert.Contains(t, envStr, `role: "test-single-app-role"`)
	assert.Contains(t, envStr, `path: "apps/test-single-app"`)
	assert.NotContains(t, envStr, "test-single-app-test-single-app")
	assert.NotContains(t, envStr, "apps/test-single-app/test-single-app")
}

func TestGenerateWizardChart_Multi(t *testing.T) {
	params := WizardParams{
		ChartName: "test-multi-app",
		Deployments: map[string]DeploymentParams{
			"backend": {
				Replicas: intPtr(2),
				Image: ImageParams{
					Repository: "quay.io/my-org/backend-app",
					Tag:        "v1.0.0",
				},
				Service: ServiceParams{
					Port: intPtr(8080),
				},
				Route: RouteParams{
					Default: SubRouteParams{
						Enabled: true,
						Host:    "backend.default.host.com",
					},
				},
			},
			"bff": {
				Replicas: intPtr(1),
				Image: ImageParams{
					Repository: "quay.io/my-org/bff-app",
					Tag:        "v1.1.0",
				},
				Service: ServiceParams{
					Port: intPtr(5000),
				},
				Route: RouteParams{
					Default: SubRouteParams{
						Enabled: true,
						Host:    "bff.default.host.com",
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)
	assert.NotEmpty(t, files)

	// Check values.yaml contents
	valuesBytes, ok := files["values.yaml"]
	assert.True(t, ok)
	valuesStr := string(valuesBytes)
	assert.Contains(t, valuesStr, "backend:")
	assert.Contains(t, valuesStr, "bff:")
	assert.NotContains(t, valuesStr, "frontend:") // frontend should be deleted because it wasn't requested

	envBytes, ok := files["values-env.yaml"]
	assert.True(t, ok)
	assert.Contains(t, string(envBytes), "fullnameOverride: test-multi-app")
}

func TestGetModelDefaults(t *testing.T) {
	defaults, err := GetModelDefaults()
	assert.NoError(t, err)
	assert.NotNil(t, defaults)
	assert.Contains(t, defaults, "global")
	assert.Contains(t, defaults, "deploys")
}

func intPtr(val int) *int {
	return &val
}

func TestGenerateWizardChart_ZeroReplicas(t *testing.T) {
	params := WizardParams{
		ChartName: "test-zero-replicas",
		Deployments: map[string]DeploymentParams{
			"test-zero-replicas": {
				Replicas: intPtr(0),
				Image: ImageParams{
					Repository: "quay.io/my-org/my-app",
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)
	assert.NotEmpty(t, files)

	valuesBytes, ok := files["values.yaml"]
	assert.True(t, ok)
	assert.Contains(t, string(valuesBytes), "replicas: 0")
}

func TestRouteHostPrefixCalculation(t *testing.T) {
	// Single deployment
	prefix1 := getRouteHostPrefix("gotenberg", "gotenberg", "", false)
	assert.Equal(t, "gotenberg", prefix1)

	// Multi deployment - frontend component should omit suffix
	prefix2 := getRouteHostPrefix("gotenberg", "app", "", true)
	assert.Equal(t, "gotenberg", prefix2)

	// Multi deployment - path specified should omit suffix
	prefix3 := getRouteHostPrefix("gotenberg", "api", "/api", true)
	assert.Equal(t, "gotenberg", prefix3)

	// Multi deployment - generic component (api), no path, should append suffix
	prefix4 := getRouteHostPrefix("gotenberg", "api", "", true)
	assert.Equal(t, "gotenberg-api", prefix4)

	// Multi deployment - suffix already exists in component name, no double suffix
	prefix5 := getRouteHostPrefix("gotenberg", "gotenberg-api", "", true)
	assert.Equal(t, "gotenberg-api", prefix5)
}

func TestWriteTarGzStructure(t *testing.T) {
	mockFiles := map[string][]byte{
		"README.md":        []byte("readme content"),
		".gitlab-ci.yml":   []byte("ci content"),
		"values-env.yaml":  []byte("env content"),
		"Chart.yaml":       []byte("chart content"),
		"values.yaml":      []byte("values content"),
		"templates/d.yaml": []byte("deploy content"),
	}

	var buf bytes.Buffer
	err := WriteTarGz(mockFiles, "mychart", &buf)
	assert.NoError(t, err)

	// Read tar.gz content back
	gr, err := gzip.NewReader(&buf)
	assert.NoError(t, err)
	defer gr.Close()

	tr := tar.NewReader(gr)
	paths := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		paths[hdr.Name] = true
	}

	assert.True(t, paths["README.md"])
	assert.True(t, paths[".gitlab-ci.yml"])
	assert.True(t, paths["values-env.yaml"])
	assert.False(t, paths["chart/values-env.yaml"])
	assert.True(t, paths["chart/Chart.yaml"])
	assert.True(t, paths["chart/values.yaml"])
	assert.True(t, paths["chart/templates/d.yaml"])
	assert.False(t, paths["mychart/Chart.yaml"])
}

func TestTZPlacement_SingleDeploy_Default(t *testing.T) {
	params := WizardParams{
		ChartName: "test-single-tz",
		Deployments: map[string]DeploymentParams{
			"app": {
				Image: ImageParams{
					Repository: "quay.io/my-org/my-app",
					Tag:        "v1.0.0",
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])
	caStr := string(files["values-ca.yaml"])

	// In values-env.yaml, TZ must be under deploys.app.config.env, and global.config.env must be empty
	assert.Contains(t, envStr, "global:\n  config:\n    env: {}")
	assert.Contains(t, envStr, "TZ: America/Belem")

	// In values-ca.yaml, TZ must also be under deploys.app.config.env, and global.config.env must be empty
	assert.Contains(t, caStr, "global:\n  config:\n    env: {}")
	assert.Contains(t, caStr, "TZ: America/Belem")
}

func TestTZPlacement_SingleDeploy_FromGlobal(t *testing.T) {
	params := WizardParams{
		ChartName: "test-single-tz-custom",
		GlobalConfig: map[string]string{
			"TZ": "America/Manaus",
		},
		Deployments: map[string]DeploymentParams{
			"api": {
				Image: ImageParams{
					Repository: "quay.io/my-org/my-api",
					Tag:        "v1.0.0",
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])
	assert.Contains(t, envStr, "global:\n  config:\n    env: {}")
	assert.Contains(t, envStr, "TZ: America/Manaus")
}

func TestTZPlacement_MultiDeploy_Default(t *testing.T) {
	params := WizardParams{
		ChartName: "test-multi-tz",
		Deployments: map[string]DeploymentParams{
			"api": {
				Image: ImageParams{
					Repository: "quay.io/my-org/api",
					Tag:        "v1.0.0",
				},
			},
			"worker": {
				Image: ImageParams{
					Repository: "quay.io/my-org/worker",
					Tag:        "v1.0.0",
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])
	caStr := string(files["values-ca.yaml"])

	// In values-env.yaml: global has TZ, deploys have empty env
	assert.Contains(t, envStr, "global:\n  config:\n    env:\n      TZ: America/Belem")
	assert.NotContains(t, envStr, "    config:\n      env:\n        TZ:")

	// In values-ca.yaml: global has TZ, deploys have empty env
	assert.Contains(t, caStr, "global:\n  config:\n    env:\n      TZ: America/Belem")
	assert.NotContains(t, caStr, "    config:\n      env:\n        TZ:")
}

func TestTZPlacement_MultiDeploy_Deduplicate(t *testing.T) {
	params := WizardParams{
		ChartName: "test-multi-tz-dedup",
		Deployments: map[string]DeploymentParams{
			"api": {
				Image: ImageParams{
					Repository: "quay.io/my-org/api",
					Tag:        "v1.0.0",
				},
				Config: &ConfigParams{
					Env: map[string]string{
						"TZ":       "America/Belem",
						"APP_PORT": "8080",
					},
				},
			},
			"worker": {
				Image: ImageParams{
					Repository: "quay.io/my-org/worker",
					Tag:        "v1.0.0",
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])

	// Global has TZ
	assert.Contains(t, envStr, "global:\n  config:\n    env:\n      TZ: America/Belem")
	// API has APP_PORT but not duplicate TZ
	assert.Contains(t, envStr, "APP_PORT: \"8080\"")
	assert.NotContains(t, envStr, "      env:\n        TZ:")
}

func TestPodAntiAffinity_PreservedWithNodeSelector(t *testing.T) {
	params := WizardParams{
		ChartName: "my-service",
		Deployments: map[string]DeploymentParams{
			"my-service": {
				Image: ImageParams{
					Repository: "quay.io/tjpa/my-service",
					Tag:        "v1.0.0",
				},
				Scheduling: &SchedulingParams{
					NodeSelector: map[string]interface{}{
						"node-role.kubernetes.io/worker": "",
						"topology.kubernetes.io/zone":   "zone-a",
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])

	// 1. Verify custom nodeSelector is retained
	assert.Contains(t, envStr, "node-role.kubernetes.io/worker:")
	assert.Contains(t, envStr, "topology.kubernetes.io/zone: zone-a")

	// 2. Verify tolerations are initialized
	assert.Contains(t, envStr, "tolerations: []")

	// 3. Verify podAntiAffinity was backfilled / preserved
	assert.Contains(t, envStr, "affinity:")
	assert.Contains(t, envStr, "podAntiAffinity:")
	assert.Contains(t, envStr, "topologyKey: kubernetes.io/hostname")
	assert.Contains(t, envStr, "key: app.kubernetes.io/component")
	assert.Contains(t, envStr, "- my-service")
}

func TestPodAntiAffinity_BackfilledWithNodeAffinity(t *testing.T) {
	params := WizardParams{
		ChartName: "multi-svc",
		Deployments: map[string]DeploymentParams{
			"api": {
				Image: ImageParams{
					Repository: "quay.io/tjpa/api",
					Tag:        "v1.0.0",
				},
				Scheduling: &SchedulingParams{
					Affinity: &AffinityParams{
						NodeAffinity: map[string]interface{}{
							"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
								"nodeSelectorTerms": []interface{}{
									map[string]interface{}{
										"matchExpressions": []interface{}{
											map[string]interface{}{
												"key":      "kubernetes.io/arch",
												"operator": "In",
												"values":   []interface{}{"amd64"},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])

	// Custom nodeAffinity must be preserved
	assert.Contains(t, envStr, "nodeAffinity:")
	assert.Contains(t, envStr, "kubernetes.io/arch")

	// podAntiAffinity must be backfilled with component name
	assert.Contains(t, envStr, "podAntiAffinity:")
	assert.Contains(t, envStr, "- multi-svc-api")
}

func TestPodAntiAffinity_PreservesCustomPodAntiAffinity(t *testing.T) {
	params := WizardParams{
		ChartName: "custom-ha",
		Deployments: map[string]DeploymentParams{
			"app": {
				Image: ImageParams{
					Repository: "quay.io/tjpa/app",
					Tag:        "v1.0.0",
				},
				Scheduling: &SchedulingParams{
					Affinity: &AffinityParams{
						PodAntiAffinity: map[string]interface{}{
							"requiredDuringSchedulingIgnoredDuringExecution": []interface{}{
								map[string]interface{}{
									"labelSelector": map[string]interface{}{
										"matchLabels": map[string]interface{}{
											"custom-app": "strict",
										},
									},
									"topologyKey": "topology.kubernetes.io/zone",
								},
							},
						},
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	envStr := string(files["values-env.yaml"])

	// Custom requiredDuringSchedulingIgnoredDuringExecution must NOT be overwritten
	assert.Contains(t, envStr, "requiredDuringSchedulingIgnoredDuringExecution:")
	assert.Contains(t, envStr, "custom-app: strict")
	assert.Contains(t, envStr, "topology.kubernetes.io/zone")
	// Must not have preferredDuringSchedulingIgnoredDuringExecution injected
	assert.NotContains(t, envStr, "preferredDuringSchedulingIgnoredDuringExecution:")
}

func TestInitAndExtraContainers_MappedToSimpleValues(t *testing.T) {
	enabledFalse := false
	params := WizardParams{
		ChartName: "containers-test",
		Deployments: map[string]DeploymentParams{
			"api": {
				Image: ImageParams{
					Repository: "quay.io/tjpa/api",
					Tag:        "v1.0.0",
				},
				InitContainers: map[string]*SidecarParams{
					"db-migrate": {
						Image: ImageParams{
							Repository: "quay.io/tjpa/db-migrate",
							Tag:        "v1.2.3",
						},
						Resources: &ResourceParams{
							Limits: map[string]interface{}{"memory": "256Mi", "cpu": "200m"},
						},
					},
					"disabled-init": {
						Enabled: &enabledFalse,
						Image: ImageParams{
							Repository: "quay.io/tjpa/disabled-init",
							Tag:        "v0.1.0",
						},
					},
				},
				ExtraContainers: map[string]*SidecarParams{
					"metrics-exporter": {
						Image: ImageParams{
							Repository: "quay.io/tjpa/metrics-exporter",
							Tag:        "v0.9.1",
						},
						Resources: &ResourceParams{
							Limits: map[string]interface{}{"memory": "128Mi", "cpu": "100m"},
						},
					},
				},
			},
		},
		CronJobs: map[string]DeploymentParams{
			"batch-job": {
				Image: ImageParams{
					Repository: "quay.io/tjpa/batch",
					Tag:        "v2.0.0",
				},
				InitContainers: map[string]*SidecarParams{
					"prep": {
						Image: ImageParams{
							Repository: "quay.io/tjpa/prep",
							Tag:        "v1.0.0",
						},
					},
				},
				ExtraContainers: map[string]*SidecarParams{
					"sidecar": {
						Image: ImageParams{
							Repository: "quay.io/tjpa/sidecar",
							Tag:        "v1.0.0",
						},
					},
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)

	valuesYaml := string(files["values.yaml"])
	valuesEnvYaml := string(files["values-env.yaml"])

	// 1. Check values.yaml (simple defaults) contains container images and enabled flags
	// Deployment initContainers
	assert.Contains(t, valuesYaml, "db-migrate:")
	assert.Contains(t, valuesYaml, "quay.io/tjpa/db-migrate")
	assert.Contains(t, valuesYaml, "v1.2.3")
	assert.Contains(t, valuesYaml, "disabled-init:")
	assert.Contains(t, valuesYaml, "enabled: false")

	// Deployment extraContainers
	assert.Contains(t, valuesYaml, "metrics-exporter:")
	assert.Contains(t, valuesYaml, "quay.io/tjpa/metrics-exporter")
	assert.Contains(t, valuesYaml, "v0.9.1")

	// CronJob initContainers & extraContainers
	assert.Contains(t, valuesYaml, "prep:")
	assert.Contains(t, valuesYaml, "quay.io/tjpa/prep")
	assert.Contains(t, valuesYaml, "sidecar:")
	assert.Contains(t, valuesYaml, "quay.io/tjpa/sidecar")

	// Simple values.yaml must NOT leak environment-specific operational settings like resources
	var parsedValues map[string]interface{}
	assert.NoError(t, yaml.Unmarshal(files["values.yaml"], &parsedValues))
	deploys, ok := parsedValues["deploys"].(map[string]interface{})
	assert.True(t, ok)
	apiMap, ok := deploys["api"].(map[string]interface{})
	assert.True(t, ok)
	inits, ok := apiMap["initContainers"].(map[string]interface{})
	assert.True(t, ok)
	dbMigrate, ok := inits["db-migrate"].(map[string]interface{})
	assert.True(t, ok)
	assert.Nil(t, dbMigrate["resources"], "resources should not be present in values.yaml for initContainers")

	// 2. Check values-env.yaml contains full definitions with resources and backfilled ephemeral-storage
	var parsedEnv map[string]interface{}
	assert.NoError(t, yaml.Unmarshal(files["values-env.yaml"], &parsedEnv))
	envDeploys, ok := parsedEnv["deploys"].(map[string]interface{})
	assert.True(t, ok)
	envApi, ok := envDeploys["api"].(map[string]interface{})
	assert.True(t, ok)
	envInits, ok := envApi["initContainers"].(map[string]interface{})
	assert.True(t, ok)
	envDbMigrate, ok := envInits["db-migrate"].(map[string]interface{})
	assert.True(t, ok)
	assert.NotNil(t, envDbMigrate["resources"], "resources must be present in values-env.yaml for initContainers")
	assert.Contains(t, valuesEnvYaml, "ephemeral-storage: 1Gi")
}

func TestGenerateWizardChart_CentralMode(t *testing.T) {
	params := WizardParams{
		ChartName:       "test-central-app",
		DevRepoURL:      "http://gitlab.example.com/squad/test-central-app.git",
		UseCentralChart: true,
		Deployments: map[string]DeploymentParams{
			"test-central-app": {
				Replicas: intPtr(2),
				Image: ImageParams{
					Repository: "quay.io/my-org/test-central-app",
					Tag:        "1.0.0",
				},
				Service: ServiceParams{
					Port: intPtr(8080),
				},
			},
		},
	}

	files, err := GenerateWizardChart(params)
	assert.NoError(t, err)
	assert.NotEmpty(t, files)

	// Lean mode must include Chart.yaml, values-env.yaml, values-ca.yaml, .gitlab-ci.yml, README.md
	assert.Contains(t, files, "Chart.yaml")
	assert.Contains(t, files, "values-env.yaml")
	assert.Contains(t, files, "values-ca.yaml")
	assert.Contains(t, files, ".gitlab-ci.yml")
	assert.Contains(t, files, "README.md")

	// Lean mode must NOT include templates/, files/.gitkeep, or redundant values.yaml
	assert.NotContains(t, files, "values.yaml")
	assert.NotContains(t, files, "files/.gitkeep")
	for name := range files {
		assert.NotContains(t, name, "templates/", "central chart mode must not emit templates")
	}

	// Chart.yaml must preserve central chart SemVer version from models/central/Chart.yaml and include dev source repo
	centralChartBytes, err := roothelmify.ModelsFS.ReadFile("models/central/Chart.yaml")
	assert.NoError(t, err)
	var centralMeta struct {
		Version string `yaml:"version"`
	}
	assert.NoError(t, yaml.Unmarshal(centralChartBytes, &centralMeta))

	chartStr := string(files["Chart.yaml"])
	assert.Contains(t, chartStr, "name: test-central-app")
	assert.Contains(t, chartStr, "version: "+centralMeta.Version)
	assert.Contains(t, chartStr, "http://gitlab.example.com/squad/test-central-app.git")
}

func TestWriteTarGzStructure_CentralMode(t *testing.T) {
	mockFiles := map[string][]byte{
		"README.md":       []byte("readme content"),
		".gitlab-ci.yml":  []byte("ci content"),
		"values-env.yaml": []byte("env content"),
		"values-ca.yaml":  []byte("ca content"),
		"Chart.yaml":      []byte("chart content"),
	}

	var buf bytes.Buffer
	err := WriteTarGz(mockFiles, "mychart", &buf)
	assert.NoError(t, err)

	gr, err := gzip.NewReader(&buf)
	assert.NoError(t, err)
	defer gr.Close()

	tr := tar.NewReader(gr)
	paths := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		assert.NoError(t, err)
		paths[hdr.Name] = true
	}

	// All files must be at root (no chart/ directory)
	assert.True(t, paths["README.md"])
	assert.True(t, paths[".gitlab-ci.yml"])
	assert.True(t, paths["values-env.yaml"])
	assert.True(t, paths["values-ca.yaml"])
	assert.True(t, paths["Chart.yaml"])
	assert.False(t, paths["chart/Chart.yaml"])
}
