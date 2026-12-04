package helm

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	roothelmify "github.com/danilonicioka/helmify"
	"github.com/danilonicioka/helmify/pkg/config"
	"github.com/sirupsen/logrus"
	"github.com/danilonicioka/helmify/pkg/decoder"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type VolumeMapping struct {
	MountPath  string
	SubPath    string
	SourceType  string // "configMap" or "secret"
	SourceName  string
	SidecarName string // set if mounted by a sidecar
}

func cleanMultilineString(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t\r")
	}
	return strings.Join(lines, "\n")
}

type EnvTarget struct {
	CompName string
	SidecarName string
	IsMain bool
	RefCount int
}

func ExtractWizardParams(reader io.Reader, conf config.Config) (WizardParams, error) {
	stop := make(chan struct{})
	defer close(stop)

	streamedObjects := decoder.Decode(stop, reader)

	params := WizardParams{
		ChartName:       conf.ChartName,
		DevRepoURL:      conf.DevRepoURL,
		UseCentralChart: conf.UseCentralChart,
		Deployments:     make(map[string]DeploymentParams),
		GlobalConfig:    make(map[string]string),
		GlobalSecret:    make(map[string]string),
	}

	var objects []*unstructured.Unstructured
	for obj := range streamedObjects {
		objects = append(objects, obj)
	}
	logrus.Infof("Extracted %d objects", len(objects))
	envTracker := make(map[string]*EnvTarget)

	volMappings := make(map[string][]VolumeMapping)
	pvcToComp := make(map[string]struct{CompName, VolName string})

	// Pass 1: Discover all Deployments/StatefulSets/DaemonSets
	var compNames []string
	for _, obj := range objects {
		kind := obj.GetKind()
		if kind == "Deployment" || kind == "StatefulSet" || kind == "DaemonSet" || kind == "CronJob" {
			name := obj.GetName()

			// Strip default Helm release name prefixes ('release-name-' / 'RELEASE-NAME-')
			cleanName := name
			if strings.HasPrefix(strings.ToLower(cleanName), "release-name-") {
				cleanName = cleanName[len("release-name-"):]
			}
			// Strip chart name prefix to cleanly determine component names (e.g. 'entremanas-api' -> 'api')
			if conf.ChartName != "" && strings.HasPrefix(cleanName, conf.ChartName+"-") {
				cleanName = strings.TrimPrefix(cleanName, conf.ChartName+"-")
			} else if conf.ChartName != "" && strings.HasPrefix(cleanName, conf.ChartName) {
				cleanName = strings.TrimPrefix(cleanName, conf.ChartName)
				cleanName = strings.TrimPrefix(cleanName, "-")
			}
			if cleanName != "" {
				name = cleanName
			}
			compNames = append(compNames, name)
			compName := name

			var depParams DeploymentParams
			if kind == "CronJob" {
				depParams = DeploymentParams{
					WorkloadType: "CronJob",
					Config:       &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
					Secrets:      &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
				}
				if schedule, found, _ := unstructured.NestedString(obj.Object, "spec", "schedule"); found {
					depParams.Schedule = schedule
				}
				if suspend, found, _ := unstructured.NestedBool(obj.Object, "spec", "suspend"); found {
					depParams.Suspend = &suspend
				}
				if cp, found, _ := unstructured.NestedString(obj.Object, "spec", "concurrencyPolicy"); found {
					depParams.ConcurrencyPolicy = cp
				}
			} else {
				depParams = DeploymentParams{
					WorkloadType: kind,
					Config:       &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
					Secrets:      &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
				}
				// Extract Replicas for non-CronJobs
				replicas, found, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
				if err == nil && found {
					r := int(replicas)
					depParams.Replicas = &r
				}
				
				// Extract Strategy
				if strategy, found, err := unstructured.NestedMap(obj.Object, "spec", "strategy"); err == nil && found {
					depParams.Strategy = strategy
				} else if updateStrategy, found, err := unstructured.NestedMap(obj.Object, "spec", "updateStrategy"); err == nil && found {
					depParams.Strategy = updateStrategy
				}
			}

			// Pod spec path differs for CronJobs
			podSpecPath := []string{"spec", "template", "spec"}
			if kind == "CronJob" {
				podSpecPath = []string{"spec", "jobTemplate", "spec", "template", "spec"}
			}

			// First, extract volumes and populate volSources
			volumesPath := append(podSpecPath, "volumes")
			volumes, vOk, _ := unstructured.NestedSlice(obj.Object, volumesPath...)
			volSources := make(map[string]struct{Type, Name string})
			if vOk && len(volumes) > 0 {
				for _, v := range volumes {
					vol := v.(map[string]interface{})
					vName, _, _ := unstructured.NestedString(vol, "name")
					if cm, ok, _ := unstructured.NestedMap(vol, "configMap"); ok {
						cmName, _, _ := unstructured.NestedString(cm, "name")
						volSources[vName] = struct{Type, Name string}{"configMap", cmName}
					} else if secret, ok, _ := unstructured.NestedMap(vol, "secret"); ok {
						secName, _, _ := unstructured.NestedString(secret, "secretName")
						volSources[vName] = struct{Type, Name string}{"secret", secName}
					} else if _, ok, _ := unstructured.NestedMap(vol, "emptyDir"); ok {
						volSources[vName] = struct{Type, Name string}{"emptyDir", ""}
						depParams.Persistence.Enabled = true
						depParams.Persistence.Ephemeral = true
					} else if pvc, ok, _ := unstructured.NestedMap(vol, "persistentVolumeClaim"); ok {
						pvcName, _, _ := unstructured.NestedString(pvc, "claimName")
						volSources[vName] = struct{Type, Name string}{"persistentVolumeClaim", pvcName}
						depParams.Persistence.Enabled = true
						depParams.Persistence.Ephemeral = false
						if pvcName != "" {
							pvcToComp[pvcName] = struct{CompName, VolName string}{compName, vName}
						}
					}
				}
			}

			imagePullSecrets, found, err := unstructured.NestedSlice(obj.Object, append(podSpecPath, "imagePullSecrets")...)
			if err == nil && found {
				for _, s := range imagePullSecrets {
					if secretMap, ok := s.(map[string]interface{}); ok {
						if name, ok := secretMap["name"].(string); ok && strings.HasSuffix(name, "-registry") {
							params.HasRegistrySecret = true
							continue
						}
						depParams.Image.PullSecrets = append(depParams.Image.PullSecrets, secretMap)
					}
				}
			}

			podAnnotations, found, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "annotations")
			if found {
				for k, v := range podAnnotations {
					if strings.HasPrefix(k, "instrumentation.opentelemetry.io/inject-") {
						if depParams.Instrumentation == nil {
							depParams.Instrumentation = &InstrumentationParams{}
						}
						depParams.Instrumentation.Enabled = true
						if v != "false" {
							lang := strings.TrimPrefix(k, "instrumentation.opentelemetry.io/inject-")
							depParams.Instrumentation.Language = lang
						}
					}
				}
			}

			containersPath := append(podSpecPath, "containers")
			containers, found, err := unstructured.NestedSlice(obj.Object, containersPath...)
			if err == nil && found && len(containers) > 0 {
				container := containers[0].(map[string]interface{})
				populateContainerParams(&depParams, container, volSources, envTracker, obj.GetName())

				if len(containers) > 1 {
					if depParams.ExtraContainers == nil {
						depParams.ExtraContainers = make(map[string]*SidecarParams)
					}
					for i := 1; i < len(containers); i++ {
						if containerMap, ok := containers[i].(map[string]interface{}); ok {
							name, _, _ := unstructured.NestedString(containerMap, "name")
							if name == "" {
								name = fmt.Sprintf("sidecar-%d", i)
							}
							sidecarParams := &SidecarParams{
								Config:       &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
								Secrets:      &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
							}
							populateSidecarParams(sidecarParams, containerMap, containers[0].(map[string]interface{}), volSources, envTracker, obj.GetName(), name)
							depParams.ExtraContainers[name] = sidecarParams
						}
					}
				}
			}

			initContainersPath := append(podSpecPath, "initContainers")
			initContainers, found, err := unstructured.NestedSlice(obj.Object, initContainersPath...)
			if err == nil && found && len(initContainers) > 0 {
				if depParams.InitContainers == nil {
					depParams.InitContainers = make(map[string]*SidecarParams)
				}
				for i := 0; i < len(initContainers); i++ {
					if containerMap, ok := initContainers[i].(map[string]interface{}); ok {
						name, _, _ := unstructured.NestedString(containerMap, "name")
						if name == "" {
							name = fmt.Sprintf("init-%d", i)
						}
						sidecarParams := &SidecarParams{
							Config:       &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
							Secrets:      &ConfigParams{Env: make(map[string]string), Files: make(map[string]CustomFileParams)},
						}
						populateSidecarParams(sidecarParams, containerMap, containers[0].(map[string]interface{}), volSources, envTracker, obj.GetName(), name)
						depParams.InitContainers[name] = sidecarParams
					}
				}
			}

			affinityPath := append(podSpecPath, "affinity")
			if affinity, ok, _ := unstructured.NestedMap(obj.Object, affinityPath...); ok && len(affinity) > 0 {
				if b, err := json.Marshal(affinity); err == nil {
					b = bytes.ReplaceAll(b, []byte("app.kubernetes.io/name"), []byte("app.kubernetes.io/component"))
					var modernAffinity AffinityParams
					if json.Unmarshal(b, &modernAffinity) == nil {
						if depParams.Scheduling == nil { depParams.Scheduling = &SchedulingParams{} }
						depParams.Scheduling.Affinity = &modernAffinity
					}
				}
			}
			nodeSelectorPath := append(podSpecPath, "nodeSelector")
			if nodeSelector, ok, _ := unstructured.NestedMap(obj.Object, nodeSelectorPath...); ok && len(nodeSelector) > 0 {
				if depParams.Scheduling == nil { depParams.Scheduling = &SchedulingParams{} }
				depParams.Scheduling.NodeSelector = nodeSelector
			}
			tolerationsPath := append(podSpecPath, "tolerations")
			if tolerations, ok, _ := unstructured.NestedSlice(obj.Object, tolerationsPath...); ok && len(tolerations) > 0 {
				if depParams.Scheduling == nil { depParams.Scheduling = &SchedulingParams{} }
				depParams.Scheduling.Tolerations = tolerations
			}
			
			if podSec, ok, _ := unstructured.NestedMap(obj.Object, append(podSpecPath, "securityContext")...); ok && len(podSec) > 0 {
				depParams.PodSecurityContext = podSec
			}
			if hostAliases, ok, _ := unstructured.NestedSlice(obj.Object, append(podSpecPath, "hostAliases")...); ok && len(hostAliases) > 0 {
				var aliases []map[string]interface{}
				for _, h := range hostAliases {
					if ha, ok := h.(map[string]interface{}); ok {
						aliases = append(aliases, ha)
					}
				}
				depParams.HostAliases = aliases
			}
			if tsc, ok, _ := unstructured.NestedSlice(obj.Object, append(podSpecPath, "topologySpreadConstraints")...); ok && len(tsc) > 0 {
				var spread []map[string]interface{}
				for _, t := range tsc {
					if ts, ok := t.(map[string]interface{}); ok {
						spread = append(spread, ts)
					}
				}
				depParams.TopologySpreadConstraints = spread
			}
			if priority, ok, _ := unstructured.NestedString(obj.Object, append(podSpecPath, "priorityClassName")...); ok && priority != "" {
				depParams.PriorityClassName = priority
			}
			if grace, ok, _ := unstructured.NestedInt64(obj.Object, append(podSpecPath, "terminationGracePeriodSeconds")...); ok {
				var g int64 = grace
				depParams.TerminationGracePeriodSeconds = &g
			}

			// Track volume mappings for Pass 2 (Custom Files routing)
			var currentVols []VolumeMapping
			if len(containers) > 0 {
				container := containers[0].(map[string]interface{})
				if mounts, mOk, _ := unstructured.NestedSlice(container, "volumeMounts"); mOk {
					for _, m := range mounts {
						mount := m.(map[string]interface{})
						name, _, _ := unstructured.NestedString(mount, "name")
						mountPath, _, _ := unstructured.NestedString(mount, "mountPath")
						subPath, _, _ := unstructured.NestedString(mount, "subPath")
						if src, found := volSources[name]; found {
							currentVols = append(currentVols, VolumeMapping{
								MountPath:  mountPath,
								SubPath:    subPath,
								SourceType: src.Type,
								SourceName: src.Name,
							})
						}
					}
				}
			}
			if len(containers) > 1 {
				for i := 1; i < len(containers); i++ {
					container := containers[i].(map[string]interface{})
					sidecarName, _, _ := unstructured.NestedString(container, "name")
					if sidecarName == "" {
						sidecarName = fmt.Sprintf("sidecar-%d", i)
					}
					if mounts, mOk, _ := unstructured.NestedSlice(container, "volumeMounts"); mOk {
						for _, m := range mounts {
							mount := m.(map[string]interface{})
							name, _, _ := unstructured.NestedString(mount, "name")
							mountPath, _, _ := unstructured.NestedString(mount, "mountPath")
							subPath, _, _ := unstructured.NestedString(mount, "subPath")
							if src, found := volSources[name]; found {
								currentVols = append(currentVols, VolumeMapping{
									MountPath:   mountPath,
									SubPath:     subPath,
									SourceType:  src.Type,
									SourceName:  src.Name,
									SidecarName: sidecarName,
								})
							}
						}
					}
				}
			}
			if len(initContainers) > 0 {
				for i := 0; i < len(initContainers); i++ {
					container := initContainers[i].(map[string]interface{})
					sidecarName, _, _ := unstructured.NestedString(container, "name")
					if sidecarName == "" {
						sidecarName = fmt.Sprintf("init-%d", i)
					}
					if mounts, mOk, _ := unstructured.NestedSlice(container, "volumeMounts"); mOk {
						for _, m := range mounts {
							mount := m.(map[string]interface{})
							name, _, _ := unstructured.NestedString(mount, "name")
							mountPath, _, _ := unstructured.NestedString(mount, "mountPath")
							subPath, _, _ := unstructured.NestedString(mount, "subPath")
							if src, found := volSources[name]; found {
								currentVols = append(currentVols, VolumeMapping{
									MountPath:   mountPath,
									SubPath:     subPath,
									SourceType:  src.Type,
									SourceName:  src.Name,
									SidecarName: sidecarName,
								})
							}
						}
					}
				}
			}
			volMappings[name] = currentVols

			// Extract annotations/labels
			labels := obj.GetLabels()
			if runtime, ok := labels["app.openshift.io/runtime"]; ok {
				depParams.Runtime = runtime
			}
			// Capture all non-system labels
			skipLabelPrefixes := []string{
				"app.kubernetes.io/", "helm.sh/", "app.openshift.io/runtime",
			}
			for k, v := range labels {
				skip := false
				for _, prefix := range skipLabelPrefixes {
					if strings.HasPrefix(k, prefix) || k == prefix {
						skip = true
						break
					}
				}
				if !skip {
					if depParams.Labels == nil {
						depParams.Labels = make(map[string]string)
					}
					depParams.Labels[k] = v
				}
			}

			annotations := obj.GetAnnotations()
			if overview, ok := annotations["console.alpha.openshift.io/overview-app-route"]; ok {
				depParams.OverviewAppRoute = overview
			}
			// Capture all non-system annotations (skip kubectl, deployment.kubernetes.io, etc.)
			skipAnnotationPrefixes := []string{
				"kubectl.kubernetes.io/", "deployment.kubernetes.io/",
				"deprecated.deployment.rollback-to", "pod-template-hash",
				"app.openshift.io/connects-to", // handled separately via ConnectsTo
			}
			for k, v := range annotations {
				skip := false
				for _, prefix := range skipAnnotationPrefixes {
					if strings.HasPrefix(k, prefix) || k == prefix {
						skip = true
						break
					}
				}
				if !skip {
					if depParams.Annotations == nil {
						depParams.Annotations = make(map[string]string)
					}
					depParams.Annotations[k] = v
				}
			}

			params.Deployments[name] = depParams
		}
	}

	// Helper to find the closest matching component name
	findComponent := func(objName string, labels map[string]string) string {
		if strings.Contains(objName, "-global") {
			return ""
		}
		if comp, ok := labels["app.kubernetes.io/component"]; ok {
			cleanComp := comp
			if strings.HasPrefix(strings.ToLower(cleanComp), "release-name-") {
				cleanComp = cleanComp[len("release-name-"):]
			}
			if conf.ChartName != "" && strings.HasPrefix(cleanComp, conf.ChartName+"-") {
				cleanComp = strings.TrimPrefix(cleanComp, conf.ChartName+"-")
			}
			if _, exists := params.Deployments[cleanComp]; exists {
				return cleanComp
			}
			if _, exists := params.Deployments[comp]; exists {
				return comp
			}
		}
		for _, c := range compNames {
			if strings.Contains(objName, c) {
				return c
			}
		}
		if len(compNames) > 0 {
			return compNames[0]
		}
		return ""
	}

	// Pass 1.5: Process PVCs and map properties to deployments/sidecars
	for _, obj := range objects {
		if obj.GetKind() == "PersistentVolumeClaim" {
			name := obj.GetName()
			// Find which component uses this PVC
			var targetComp string
			var targetSidecar string
			var isSidecar bool
			var targetVolName string

			if usage, ok := pvcToComp[name]; ok {
				targetComp = usage.CompName
				targetVolName = usage.VolName
			}

			if targetComp == "" {
				for depName := range params.Deployments {
					cleanName := name
					if strings.HasPrefix(strings.ToLower(cleanName), "release-name-") {
						cleanName = cleanName[len("release-name-"):]
					}
					if conf.ChartName != "" && strings.HasPrefix(cleanName, conf.ChartName+"-") {
						cleanName = strings.TrimPrefix(cleanName, conf.ChartName+"-")
					} else if conf.ChartName != "" && strings.HasPrefix(cleanName, conf.ChartName) {
						cleanName = strings.TrimPrefix(cleanName, conf.ChartName)
						cleanName = strings.TrimPrefix(cleanName, "-")
					}

					if cleanName == depName {
						targetComp = depName
					} else if strings.HasPrefix(cleanName, depName+"-init-") {
						targetComp = depName
						targetSidecar = strings.TrimPrefix(cleanName, depName+"-init-")
						isSidecar = true
					} else if strings.HasPrefix(cleanName, depName+"-") {
						targetComp = depName
						targetSidecar = strings.TrimPrefix(cleanName, depName+"-")
						isSidecar = true
					}
				}
			}

			if targetComp != "" {
				depParams := params.Deployments[targetComp]
				req, found, _ := unstructured.NestedString(obj.Object, "spec", "resources", "requests", "storage")

				var accessModes []string
				amSlice, foundAM, _ := unstructured.NestedStringSlice(obj.Object, "spec", "accessModes")
				if foundAM && len(amSlice) > 0 {
					accessModes = amSlice
				}

				sc, foundSC, _ := unstructured.NestedString(obj.Object, "spec", "storageClassName")

				if isSidecar {
					var sidecarParams *SidecarParams
					if scp, ok := depParams.ExtraContainers[targetSidecar]; ok {
						sidecarParams = scp
					} else if scp, ok := depParams.InitContainers[targetSidecar]; ok {
						sidecarParams = scp
					}

					if sidecarParams != nil {
						if targetVolName == "" {
							targetVolName = "data"
						}
						if sidecarParams.Volumes == nil {
							sidecarParams.Volumes = make(map[string]VolumeParams)
						}
						vParam := sidecarParams.Volumes[targetVolName]
						vParam.Enabled = true
						if found && req != "" {
							vParam.StorageRequest = req
						}
						if foundAM && len(accessModes) > 0 {
							vParam.AccessMode = accessModes[0]
						}
						if foundSC {
							if sc == "" {
								vParam.StorageClass = "-"
							} else {
								vParam.StorageClass = sc
							}
						}
						sidecarParams.Volumes[targetVolName] = vParam
					}
				} else {
					if targetVolName == "" {
						targetVolName = "data"
					}
					if depParams.Volumes == nil {
						depParams.Volumes = make(map[string]VolumeParams)
					}
					vParam := depParams.Volumes[targetVolName]
					vParam.Enabled = true

					if found && req != "" {
						vParam.StorageRequest = req
						depParams.Persistence.StorageRequest = req
					}
					if foundAM && len(accessModes) > 0 {
						vParam.AccessMode = accessModes[0]
						depParams.Persistence.AccessMode = accessModes[0]
					}
					if foundSC {
						if sc == "" {
							vParam.StorageClass = "-"
							depParams.Persistence.StorageClass = "-"
						} else {
							vParam.StorageClass = sc
							depParams.Persistence.StorageClass = sc
						}
					}
					depParams.Volumes[targetVolName] = vParam
				}
				params.Deployments[targetComp] = depParams
			}
		}
	}

	// Pass 2: Map Services, ConfigMaps, Secrets, Routes
	for _, obj := range objects {
		kind := obj.GetKind()
		name := obj.GetName()
		compName := findComponent(name, obj.GetLabels())

		switch kind {
		case "Service":
			if compName == "" {
				continue
			}
			depParams := params.Deployments[compName]
			ports, found, err := unstructured.NestedSlice(obj.Object, "spec", "ports")
			if err == nil && found && len(ports) > 0 {
				if depParams.Service.Ports == nil {
					depParams.Service.Ports = make(map[string]struct {
						Port          int    `json:"port" yaml:"port"`
						ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
						Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
					})
				}
				for _, p := range ports {
					portMap := p.(map[string]interface{})
					name, _, _ := unstructured.NestedString(portMap, "name")
					protocol, _, _ := unstructured.NestedString(portMap, "protocol")
					
					var portVal int
					if portInt, ok := portMap["port"].(int64); ok {
						portVal = int(portInt)
					} else if portFloat, ok := portMap["port"].(float64); ok {
						portVal = int(portFloat)
					}

					var targetPortVal int
					if tpInt, ok := portMap["targetPort"].(int64); ok {
						targetPortVal = int(tpInt)
					} else if tpFloat, ok := portMap["targetPort"].(float64); ok {
						targetPortVal = int(tpFloat)
					}

					if portVal > 0 {
						if name == "" {
							name = fmt.Sprintf("%d-%s", portVal, strings.ToLower(protocol))
							if protocol == "" {
								name = fmt.Sprintf("%d-tcp", portVal)
							}
						}

						var containerPortVal int
						if existing, ok := depParams.Service.Ports[name]; ok {
							containerPortVal = existing.ContainerPort
							if containerPortVal == 0 && existing.Port != portVal {
								containerPortVal = existing.Port
							}
						}
						if targetPortVal > 0 {
							containerPortVal = targetPortVal
						}

						pEntry := struct {
							Port          int    `json:"port" yaml:"port"`
							ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
							Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
						}{Port: portVal, Protocol: protocol}
						if containerPortVal > 0 && containerPortVal != portVal {
							pEntry.ContainerPort = containerPortVal
						}

						depParams.Service.Ports[name] = pEntry
						
						// Maintain backward compatibility for single-port fields
						if depParams.Service.Port == nil || name == "http" {
							pCopy := portVal
							depParams.Service.Port = &pCopy
						}
					}
				}
			}
			params.Deployments[compName] = depParams

		case "ConfigMap":
			data, found, err := unstructured.NestedMap(obj.Object, "data")
			if err == nil && found {
				objName := obj.GetName()
				isMounted := false
				for depName, mappings := range volMappings {
					for _, m := range mappings {
						if m.SourceType == "configMap" && m.SourceName == objName {
							isMounted = true
							depParams := params.Deployments[depName]
							
							var targetFiles map[string]CustomFileParams
							if m.SidecarName != "" {
								if sidecar, ok := depParams.ExtraContainers[m.SidecarName]; ok {
									if sidecar.Config == nil {
										sidecar.Config = &ConfigParams{}
									}
									if sidecar.Config.Files == nil {
										sidecar.Config.Files = make(map[string]CustomFileParams)
									}
									targetFiles = sidecar.Config.Files
								} else if sidecar, ok := depParams.InitContainers[m.SidecarName]; ok {
									if sidecar.Config == nil {
										sidecar.Config = &ConfigParams{}
									}
									if sidecar.Config.Files == nil {
										sidecar.Config.Files = make(map[string]CustomFileParams)
									}
									targetFiles = sidecar.Config.Files
								}
							}
							
							if targetFiles == nil {
								if depParams.Config.Files == nil {
									depParams.Config.Files = make(map[string]CustomFileParams)
								}
								targetFiles = depParams.Config.Files
							}

							for k, v := range data {
								if m.SubPath == "" || m.SubPath == k {
									mntPath := m.MountPath
									if m.SubPath == "" {
										mntPath = filepath.Join(m.MountPath, k)
									}
									targetFiles[k] = CustomFileParams{
										MountPath: mntPath,
										Content:   cleanMultilineString(fmt.Sprintf("%v", v)),
									}
								}
							}
							params.Deployments[depName] = depParams
						}
					}
				}

				if !isMounted {
					if target, ok := envTracker[objName]; ok && !target.IsMain && target.RefCount == 1 {
						depParams := params.Deployments[target.CompName]
						if sidecar, ok := depParams.ExtraContainers[target.SidecarName]; ok {
							for k, v := range data {
								sidecar.Config.Env[k] = cleanMultilineString(fmt.Sprintf("%v", v))
							}
							params.Deployments[target.CompName] = depParams
						}
					} else if compName != "" {
						depParams := params.Deployments[compName]
						for k, v := range data {
							depParams.Config.Env[k] = cleanMultilineString(fmt.Sprintf("%v", v))
						}
						params.Deployments[compName] = depParams
					} else {
						for k, v := range data {
							params.GlobalConfig[k] = cleanMultilineString(fmt.Sprintf("%v", v))
						}
					}
				}
			}

		case "Secret":
			secType, _, _ := unstructured.NestedString(obj.Object, "type")
			if secType == "kubernetes.io/dockerconfigjson" {
				params.HasRegistrySecret = true
				continue
			}

			stringData, foundStr, _ := unstructured.NestedMap(obj.Object, "stringData")
			data, foundData, _ := unstructured.NestedMap(obj.Object, "data")

			objName := obj.GetName()
			compName := findComponent(objName, obj.GetLabels())

			isMounted := false
			for depName, mappings := range volMappings {
				for _, m := range mappings {
					if m.SourceType == "secret" && m.SourceName == objName {
						isMounted = true
						depParams := params.Deployments[depName]
						
						var targetFiles map[string]CustomFileParams
						if m.SidecarName != "" {
							if sidecar, ok := depParams.ExtraContainers[m.SidecarName]; ok {
								if sidecar.Secrets == nil {
									sidecar.Secrets = &ConfigParams{}
								}
								if sidecar.Secrets.Files == nil {
									sidecar.Secrets.Files = make(map[string]CustomFileParams)
								}
								targetFiles = sidecar.Secrets.Files
							} else if sidecar, ok := depParams.InitContainers[m.SidecarName]; ok {
								if sidecar.Secrets == nil {
									sidecar.Secrets = &ConfigParams{}
								}
								if sidecar.Secrets.Files == nil {
									sidecar.Secrets.Files = make(map[string]CustomFileParams)
								}
								targetFiles = sidecar.Secrets.Files
							}
						}
						
						if targetFiles == nil {
							if depParams.Secrets.Files == nil {
								depParams.Secrets.Files = make(map[string]CustomFileParams)
							}
							targetFiles = depParams.Secrets.Files
						}
						
						processSecretData := func(sourceData map[string]interface{}, decode bool) {
							for k, v := range sourceData {
								if m.SubPath == "" || m.SubPath == k {
									mntPath := m.MountPath
									if m.SubPath == "" {
										mntPath = filepath.Join(m.MountPath, k)
									}
									contentStr := fmt.Sprintf("%v", v)
									var b64enc bool
										var b64encPtr *bool
									if decode {
										if decoded, err := base64.StdEncoding.DecodeString(contentStr); err == nil {
											if utf8.Valid(decoded) {
												contentStr = string(decoded)
											} else {
												b64enc = true
											}
											b64encPtr = &b64enc
										}
									}
									targetFiles[k] = CustomFileParams{
										MountPath: mntPath,
										Content:   cleanMultilineString(contentStr),
										B64enc:    b64encPtr,
									}
								}
							}
						}
						
						if foundStr {
							processSecretData(stringData, false)
						}
						if foundData {
							processSecretData(data, true)
						}
						
						params.Deployments[depName] = depParams
					}
				}
			}

			if !isMounted {
				if target, ok := envTracker[objName]; ok && !target.IsMain && target.RefCount == 1 {
					depParams := params.Deployments[target.CompName]
					if sidecar, ok := depParams.ExtraContainers[target.SidecarName]; ok {
						if foundStr {
							for k, v := range stringData {
								sidecar.Secrets.Env[k] = cleanMultilineString(fmt.Sprintf("%v", v))
							}
						}
						if foundData {
							for k, v := range data {
								if strVal, ok := v.(string); ok {
									if decoded, err := base64.StdEncoding.DecodeString(strVal); err == nil {
										sidecar.Secrets.Env[k] = cleanMultilineString(string(decoded))
									} else {
										sidecar.Secrets.Env[k] = cleanMultilineString(strVal)
									}
								}
							}
						}
						params.Deployments[target.CompName] = depParams
					}
				} else if compName == "" {
					if foundStr {
						for k, v := range stringData {
							params.GlobalSecret[k] = cleanMultilineString(fmt.Sprintf("%v", v))
						}
					}
					if foundData {
						for k, v := range data {
							if strVal, ok := v.(string); ok {
								if decoded, err := base64.StdEncoding.DecodeString(strVal); err == nil {
									params.GlobalSecret[k] = cleanMultilineString(string(decoded))
								} else {
									params.GlobalSecret[k] = cleanMultilineString(strVal)
								}
							}
						}
					}
				} else {
					depParams := params.Deployments[compName]
					if foundStr {
						for k, v := range stringData {
							depParams.Secrets.Env[k] = cleanMultilineString(fmt.Sprintf("%v", v))
						}
					}
					if foundData {
						for k, v := range data {
							if strVal, ok := v.(string); ok {
								if decoded, err := base64.StdEncoding.DecodeString(strVal); err == nil {
									depParams.Secrets.Env[k] = cleanMultilineString(string(decoded))
								} else {
									depParams.Secrets.Env[k] = cleanMultilineString(strVal)
								}
							}
						}
					}
					params.Deployments[compName] = depParams
				}
			}

		case "Route":
			if compName == "" {
				continue
			}
			depParams := params.Deployments[compName]

			host, _, _ := unstructured.NestedString(obj.Object, "spec", "host")
			path, _, _ := unstructured.NestedString(obj.Object, "spec", "path")

			var routeKey string
			if host == "" || strings.HasSuffix(host, config.GlobalEnvConfig.DefaultDomain) || strings.Contains(host, "apps.ocp-") {
				depParams.Route.Default.Enabled = true
				if host != "" {
					depParams.Route.Default.Host = host
				}
				routeKey = "default"
			} else if strings.HasSuffix(host, config.GlobalEnvConfig.InternalDomain) {
				depParams.Route.Internal.Enabled = true
				depParams.Route.Internal.Host = host
				routeKey = "internal"
			} else if strings.HasSuffix(host, config.GlobalEnvConfig.ExternalDomain) {
				depParams.Route.External.Enabled = true
				depParams.Route.External.Host = host
				routeKey = "external"
			} else {
				// Fallback to external if unknown
				depParams.Route.External.Enabled = true
				depParams.Route.External.Host = host
				routeKey = "external"
			}
			if path != "" {
				depParams.Route.Path = path
			}

			if depParams.Routes == nil {
				depParams.Routes = make(map[string]SubRouteParams)
			}
			if existing, exists := depParams.Routes[routeKey]; exists && existing.Host != host && host != "" {
				routeKey = name // Use resource name for additional routes
				if depParams.Route.Additional == nil {
					depParams.Route.Additional = make(map[string]SubRouteParams)
				}
				depParams.Route.Additional[routeKey] = SubRouteParams{
					Enabled: true,
					Host:    host,
					Path:    path,
				}
			}
			depParams.Routes[routeKey] = SubRouteParams{
				Enabled: true,
				Host:    host,
				Path:    path,
			}
			params.Deployments[compName] = depParams

		case "HorizontalPodAutoscaler":
			if compName == "" {
				continue
			}
			depParams := params.Deployments[compName]
			
			hpaParams := &HpaParams{
				Enabled: true,
			}
			if min, ok, _ := unstructured.NestedInt64(obj.Object, "spec", "minReplicas"); ok {
				hpaParams.MinReplicas = int(min)
			}
			if max, ok, _ := unstructured.NestedInt64(obj.Object, "spec", "maxReplicas"); ok {
				hpaParams.MaxReplicas = int(max)
			}
			if metrics, ok, _ := unstructured.NestedSlice(obj.Object, "spec", "metrics"); ok && len(metrics) > 0 {
				hpaParams.Metrics = metrics
			}
			if behavior, ok, _ := unstructured.NestedMap(obj.Object, "spec", "behavior"); ok && len(behavior) > 0 {
				hpaParams.Behavior = behavior
			}
			if depParams.Autoscaling == nil {
				depParams.Autoscaling = &AutoscalingParams{}
			}
			depParams.Autoscaling.Enabled = true
			depParams.Autoscaling.Engine = "hpa"
			depParams.Autoscaling.Hpa = hpaParams
			params.Deployments[compName] = depParams
		}
	}


	// Intercept CronJob components and map them to subcomponents
	for compName, depParams := range params.Deployments {
		if depParams.WorkloadType == "CronJob" {
			foundSub := false
			for _, sub := range params.Subcomponents {
				if sub == "cronjob" {
					foundSub = true
					break
				}
			}
			if !foundSub {
				params.Subcomponents = append(params.Subcomponents, "cronjob")
			}
			
			if params.SubcomponentsData == nil {
				params.SubcomponentsData = make(map[string]interface{})
			}
			
			cronjobData := map[string]interface{}{
				"enabled": true,
				"schedule": depParams.Schedule,
				"image": map[string]interface{}{
					"repository": depParams.Image.Repository,
					"tag": depParams.Image.Tag,
					"pullPolicy": "IfNotPresent",
				},
				"concurrencyPolicy": "Allow",
				"successfulJobsHistoryLimit": 3,
				"failedJobsHistoryLimit": 1,
				"restartPolicy": "OnFailure",
			}

			if depParams.Suspend != nil {
				cronjobData["suspend"] = *depParams.Suspend
			}
			if depParams.ConcurrencyPolicy != "" {
				cronjobData["concurrencyPolicy"] = depParams.ConcurrencyPolicy
			}
			
			if len(depParams.Command) > 0 {
				cronjobData["command"] = depParams.Command
			}
			if len(depParams.Args) > 0 {
				cronjobData["args"] = depParams.Args
			}
			if depParams.Config != nil && len(depParams.Config.Env) > 0 {
				cronjobData["config"] = map[string]interface{}{"env": depParams.Config.Env}
			}
			if depParams.Secrets != nil && len(depParams.Secrets.Env) > 0 {
				cronjobData["secrets"] = map[string]interface{}{"env": depParams.Secrets.Env}
			}
			if depParams.Resources != nil {
				cronjobData["resources"] = depParams.Resources
			}
			if depParams.Scheduling != nil {
				cronjobData["scheduling"] = depParams.Scheduling
			}
			if depParams.Persistence.Enabled {
				cronjobData["persistence"] = map[string]interface{}{
					"enabled": true,
					"mountPath": depParams.Persistence.MountPath,
					"size": "1Gi",
					"accessMode": "ReadWriteOnce",
				}
			}
			// Map configMap and Secret files
			if (depParams.Config != nil && len(depParams.Config.Files) > 0) || (depParams.Secrets != nil && len(depParams.Secrets.Files) > 0) {
				if depParams.Config != nil && len(depParams.Config.Files) > 0 {
					cmMap := make(map[string]interface{})
					for k, v := range depParams.Config.Files {
						cmMap[k] = map[string]interface{}{
							"mountPath": v.MountPath,
							"content": v.Content,
						}
					}
					if configMap, ok := cronjobData["config"].(map[string]interface{}); ok {
						configMap["files"] = cmMap
					} else {
						cronjobData["config"] = map[string]interface{}{"files": cmMap}
					}
				}
				if depParams.Secrets != nil && len(depParams.Secrets.Files) > 0 {
					secMap := make(map[string]interface{})
					for k, v := range depParams.Secrets.Files {
						secMap[k] = map[string]interface{}{
							"mountPath": v.MountPath,
							"content": v.Content,
						}
					}
					if secData, ok := cronjobData["secrets"].(map[string]interface{}); ok {
						secData["files"] = secMap
					} else {
						cronjobData["secrets"] = map[string]interface{}{"files": secMap}
					}
				}
			}

			// Assign to SubcomponentsData and remove from Deployments
			params.SubcomponentsData["cronjob"] = cronjobData
			delete(params.Deployments, compName)
		}
	}

	// Intercept known subcomponents (e.g., postgres, redis from models/subcomponents/*) by component name
	// and promote them to top-level root keys instead of nesting under deploys:
	knownSubcomponents := make(map[string]bool)
	if entries, err := roothelmify.ModelsFS.ReadDir("models/subcomponents"); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				knownSubcomponents[strings.ToLower(e.Name())] = true
			}
		}
	}
	for compName, depParams := range params.Deployments {
		subKey := strings.ToLower(compName)
		if !knownSubcomponents[subKey] {
			continue
		}
		foundSub := false
		for _, s := range params.Subcomponents {
			if s == subKey {
				foundSub = true
				break
			}
		}
		if !foundSub {
			params.Subcomponents = append(params.Subcomponents, subKey)
		}
		if params.SubcomponentsData == nil {
			params.SubcomponentsData = make(map[string]interface{})
		}
		subData := map[string]interface{}{
			"enabled": true,
		}
		if depParams.Replicas != nil {
			subData["replicas"] = *depParams.Replicas
		}
		imgMap := map[string]interface{}{}
		if depParams.Image.Repository != "" {
			imgMap["repository"] = depParams.Image.Repository
		}
		if depParams.Image.Tag != "" {
			imgMap["tag"] = depParams.Image.Tag
		}
		if depParams.Image.PullPolicy != "" {
			imgMap["pullPolicy"] = depParams.Image.PullPolicy
		}
		if len(imgMap) > 0 {
			subData["image"] = imgMap
		}
		if len(depParams.Command) > 0 {
			subData["command"] = depParams.Command
		}
		if len(depParams.Args) > 0 {
			subData["args"] = depParams.Args
		}
		if len(depParams.Labels) > 0 {
			subData["labels"] = depParams.Labels
		}
		if len(depParams.Annotations) > 0 {
			subData["annotations"] = depParams.Annotations
		}
		if depParams.Config != nil {
			cfgMap := map[string]interface{}{}
			if len(depParams.Config.Env) > 0 {
				cfgMap["env"] = depParams.Config.Env
			}
			if len(depParams.Config.Files) > 0 {
				cfgMap["files"] = depParams.Config.Files
			}
			if len(cfgMap) > 0 {
				subData["config"] = cfgMap
			}
		}
		if depParams.Secrets != nil {
			secMap := map[string]interface{}{}
			if len(depParams.Secrets.Env) > 0 {
				secMap["env"] = depParams.Secrets.Env
			}
			if len(depParams.Secrets.Files) > 0 {
				secMap["files"] = depParams.Secrets.Files
			}
			if len(secMap) > 0 {
				subData["secrets"] = secMap
			}
		}
		if len(depParams.Service.Ports) > 0 {
			portsMap := map[string]interface{}{}
			for pName, p := range depParams.Service.Ports {
				pm := map[string]interface{}{"port": p.Port}
				if p.ContainerPort > 0 && p.ContainerPort != p.Port {
					pm["containerPort"] = p.ContainerPort
				}
				if p.Protocol != "" && p.Protocol != "TCP" {
					pm["protocol"] = p.Protocol
				}
				portsMap[pName] = pm
			}
			subData["service"] = map[string]interface{}{
				"enabled": true,
				"ports":   portsMap,
			}
		}
		if depParams.Resources != nil {
			ensureEphemeralStorageDefaults(depParams.Resources)
			subData["resources"] = depParams.Resources
		}
		if depParams.Probes != nil {
			subData["probes"] = depParams.Probes
		}
		if len(depParams.Volumes) > 0 {
			subData["volumes"] = depParams.Volumes
		}
		if depParams.Strategy != nil {
			subData["strategy"] = depParams.Strategy
		}
		if depParams.Scheduling != nil {
			subData["scheduling"] = depParams.Scheduling
		}
		params.SubcomponentsData[subKey] = subData
		delete(params.Deployments, compName)
	}

	// Auto-detect components without ports or services and disable service
	for compName, depParams := range params.Deployments {
		if len(depParams.Service.Ports) == 0 && (depParams.Service.Port == nil || *depParams.Service.Port == 0) {
			disabled := false
			depParams.Service.Enabled = &disabled
			params.Deployments[compName] = depParams
		}
	}

	// Auto-detect type and normalize naming if single
	if len(params.Deployments) == 1 {
		// If there is only one component, the wizard expects it to be named the same as the chart
		var oldKey string
		for k := range params.Deployments {
			oldKey = k
			break
		}
		if oldKey != params.ChartName {
			params.Deployments[params.ChartName] = params.Deployments[oldKey]
			delete(params.Deployments, oldKey)
		}
	} else if len(params.Deployments) > 1 {
	} else if len(params.Subcomponents) == 0 && len(params.CronJobs) == 0 {
		return params, fmt.Errorf("no valid Kubernetes Deployments found in input (ensure your manifests are correct and contain at least one Deployment)")
	}

	logrus.Info("Pass 5 complete")
	return params, nil
}


func populateContainerParams(depParams *DeploymentParams, container map[string]interface{}, volSources map[string]struct{Type string; Name string}, envTracker map[string]*EnvTarget, compName string) {
	image, _, _ := unstructured.NestedString(container, "image")
	if image != "" {
		index := strings.LastIndex(image, ":")
		if strings.Contains(image, "@") && strings.Count(image, ":") >= 2 {
			last := strings.LastIndex(image, ":")
			index = strings.LastIndex(image[:last], ":")
		}
		if index < 0 {
			depParams.Image.Repository = image
			depParams.Image.Tag = "latest"
		} else {
			depParams.Image.Repository = image[:index]
			depParams.Image.Tag = image[index+1:]
		}
	}
	if command, found, _ := unstructured.NestedStringSlice(container, "command"); found && len(command) > 0 {
		depParams.Command = command
	}

	if args, found, _ := unstructured.NestedStringSlice(container, "args"); found && len(args) > 0 {
		depParams.Args = args
	}

	if ports, found, _ := unstructured.NestedSlice(container, "ports"); found && len(ports) > 0 {
		if depParams.Service.Ports == nil {
			depParams.Service.Ports = make(map[string]struct {
				Port          int    `json:"port" yaml:"port"`
				ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
				Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
			})
		}
		for _, p := range ports {
			portMap := p.(map[string]interface{})
			name, _, _ := unstructured.NestedString(portMap, "name")
			containerPort, _, _ := unstructured.NestedInt64(portMap, "containerPort")
			
			if name == "" {
				name = fmt.Sprintf("%d-tcp", containerPort)
			}
			depParams.Service.Ports[name] = struct {
				Port          int    `json:"port" yaml:"port"`
				ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
				Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
			}{
				Port:          int(containerPort),
				ContainerPort: int(containerPort),
			}
		}
	}

	// Extract Resources
	resources, resFound, _ := unstructured.NestedMap(container, "resources")
	if resFound {
		resParams := &ResourceParams{}
		if limits, ok, _ := unstructured.NestedMap(resources, "limits"); ok && len(limits) > 0 {
			resParams.Limits = limits
		}
		if requests, ok, _ := unstructured.NestedMap(resources, "requests"); ok && len(requests) > 0 {
			resParams.Requests = requests
		}
		if resParams.Limits != nil || resParams.Requests != nil {
			depParams.Resources = resParams
		}
	}

	// Extract Probes
	if p, ok, _ := unstructured.NestedMap(container, "startupProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Startup = &probe
			}
		}
	}
	if p, ok, _ := unstructured.NestedMap(container, "livenessProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Liveness = &probe
			}
		}
	}
	if p, ok, _ := unstructured.NestedMap(container, "readinessProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Readiness = &probe
			}
		}
	}

	// Extract Persistence / Volumes from volumeMounts
	mounts, ok, _ := unstructured.NestedSlice(container, "volumeMounts")
	if ok && len(mounts) > 0 {
		if depParams.Volumes == nil {
			depParams.Volumes = make(map[string]VolumeParams)
		}
		for _, m := range mounts {
			mount := m.(map[string]interface{})
			name, _, _ := unstructured.NestedString(mount, "name")

			volSrc, hasVolSrc := volSources[name]
			isConfigMapOrSecret := hasVolSrc && (volSrc.Type == "configMap" || volSrc.Type == "secret")
			if !strings.HasPrefix(name, "kube-api") && !strings.Contains(name, "default-token") && !isConfigMapOrSecret {
				path, _, _ := unstructured.NestedString(mount, "mountPath")
				vParam := depParams.Volumes[name]
				vParam.Enabled = true
				vParam.MountPath = path
				if hasVolSrc && volSrc.Type == "emptyDir" {
					vParam.Ephemeral = true
				}
				depParams.Volumes[name] = vParam

				if !depParams.Persistence.Enabled {
					depParams.Persistence.Enabled = true
					depParams.Persistence.MountPath = path
					if hasVolSrc && volSrc.Type == "emptyDir" {
						depParams.Persistence.Ephemeral = true
					}
				}
			}
		}
	}

	if secCtx, ok, _ := unstructured.NestedMap(container, "securityContext"); ok && len(secCtx) > 0 {
		depParams.SecurityContext = secCtx
	}
	if lc, ok, _ := unstructured.NestedMap(container, "lifecycle"); ok && len(lc) > 0 {
		depParams.Lifecycle = lc
	}

	// Extract envFrom for main container
	envFrom, ok, _ := unstructured.NestedSlice(container, "envFrom")
	if ok && len(envFrom) > 0 {
		for _, e := range envFrom {
			if envMap, ok := e.(map[string]interface{}); ok {
				if cmRef, ok, _ := unstructured.NestedMap(envMap, "configMapRef"); ok {
					if cmName, _, _ := unstructured.NestedString(cmRef, "name"); cmName != "" {
						if target, exists := envTracker[cmName]; exists {
							target.IsMain = true
						} else {
							envTracker[cmName] = &EnvTarget{IsMain: true}
						}
					}
				}
				if secRef, ok, _ := unstructured.NestedMap(envMap, "secretRef"); ok {
					if secName, _, _ := unstructured.NestedString(secRef, "name"); secName != "" {
						if target, exists := envTracker[secName]; exists {
							target.IsMain = true
						} else {
							envTracker[secName] = &EnvTarget{IsMain: true}
						}
					}
				}
			}
		}
	}
}


func populateSidecarParams(depParams *SidecarParams, container map[string]interface{}, mainContainer map[string]interface{}, volSources map[string]struct{Type string; Name string}, envTracker map[string]*EnvTarget, compName string, sidecarName string) {
	// Mark as enabled — if it exists in the input manifest, it's active
	t := true
	depParams.Enabled = &t

	image, _, _ := unstructured.NestedString(container, "image")
	if image != "" {
		index := strings.LastIndex(image, ":")
		if strings.Contains(image, "@") && strings.Count(image, ":") >= 2 {
			last := strings.LastIndex(image, ":")
			index = strings.LastIndex(image[:last], ":")
		}
		if index < 0 {
			depParams.Image.Repository = image
			depParams.Image.Tag = "latest"
		} else {
			depParams.Image.Repository = image[:index]
			depParams.Image.Tag = image[index+1:]
		}
	}
	if command, found, _ := unstructured.NestedStringSlice(container, "command"); found && len(command) > 0 {
		depParams.Command = command
	}

	if args, found, _ := unstructured.NestedStringSlice(container, "args"); found && len(args) > 0 {
		depParams.Args = args
	}

	if ports, found, _ := unstructured.NestedSlice(container, "ports"); found && len(ports) > 0 {
		if depParams.Service.Ports == nil {
			depParams.Service.Ports = make(map[string]struct {
				Port          int    `json:"port" yaml:"port"`
				ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
				Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
			})
		}
		for _, p := range ports {
			portMap := p.(map[string]interface{})
			name, _, _ := unstructured.NestedString(portMap, "name")
			containerPort, _, _ := unstructured.NestedInt64(portMap, "containerPort")
			
			if name == "" {
				name = fmt.Sprintf("%d-tcp", containerPort)
			}
			depParams.Service.Ports[name] = struct {
				Port          int    `json:"port" yaml:"port"`
				ContainerPort int    `json:"containerPort,omitempty" yaml:"containerPort,omitempty"`
				Protocol      string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
			}{
				Port:          int(containerPort),
				ContainerPort: int(containerPort),
			}
		}
	}

	// Extract Resources
	resources, resFound, _ := unstructured.NestedMap(container, "resources")
	if resFound {
		resParams := &ResourceParams{}
		if limits, ok, _ := unstructured.NestedMap(resources, "limits"); ok && len(limits) > 0 {
			resParams.Limits = limits
		}
		if requests, ok, _ := unstructured.NestedMap(resources, "requests"); ok && len(requests) > 0 {
			resParams.Requests = requests
		}
		if resParams.Limits != nil || resParams.Requests != nil {
			depParams.Resources = resParams
		}
	}

	// Extract Probes
	if p, ok, _ := unstructured.NestedMap(container, "startupProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Startup = &probe
			}
		}
	}
	if p, ok, _ := unstructured.NestedMap(container, "livenessProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Liveness = &probe
			}
		}
	}
	if p, ok, _ := unstructured.NestedMap(container, "readinessProbe"); ok && len(p) > 0 {
		if b, err := json.Marshal(p); err == nil {
			var probe ProbeParams
			if err := json.Unmarshal(b, &probe); err == nil {
				if depParams.Probes == nil {
					depParams.Probes = &ProbesParams{}
				}
				depParams.Probes.Readiness = &probe
			}
		}
	}

	if secCtx, ok, _ := unstructured.NestedMap(container, "securityContext"); ok && len(secCtx) > 0 {
		depParams.SecurityContext = secCtx
	}
	if lc, ok, _ := unstructured.NestedMap(container, "lifecycle"); ok && len(lc) > 0 {
		depParams.Lifecycle = lc
	}

	// Extract Volumes and SharedVolumes from volumeMounts
	mounts, ok, _ := unstructured.NestedSlice(container, "volumeMounts")
	if ok && len(mounts) > 0 {
		for _, m := range mounts {
			mount := m.(map[string]interface{})
			name, _, _ := unstructured.NestedString(mount, "name")

			volSrc, hasVolSrc := volSources[name]
			isConfigMapOrSecret := hasVolSrc && (volSrc.Type == "configMap" || volSrc.Type == "secret")
			if !strings.HasPrefix(name, "kube-api") && !strings.Contains(name, "default-token") && !isConfigMapOrSecret {
				path, _, _ := unstructured.NestedString(mount, "mountPath")
				subPath, _, _ := unstructured.NestedString(mount, "subPath")
				readOnly, _, _ := unstructured.NestedBool(mount, "readOnly")

				isShared := false
				if mainMounts, ok, _ := unstructured.NestedSlice(mainContainer, "volumeMounts"); ok {
					for _, mm := range mainMounts {
						if mainMount, ok := mm.(map[string]interface{}); ok {
							if mainMountName, _, _ := unstructured.NestedString(mainMount, "name"); mainMountName == name {
								isShared = true
								break
							}
						}
					}
				}

				if isShared {
					if depParams.SharedVolumes == nil {
						depParams.SharedVolumes = make(map[string]SharedVolumeParams)
					}
					depParams.SharedVolumes[name] = SharedVolumeParams{
						MountPath: path,
						SubPath:   subPath,
						ReadOnly:  readOnly,
					}
				} else {
					if depParams.Volumes == nil {
						depParams.Volumes = make(map[string]VolumeParams)
					}
					isEphemeral := true
					if hasVolSrc && volSrc.Type == "persistentVolumeClaim" {
						isEphemeral = false
					}
					depParams.Volumes[name] = VolumeParams{
						Enabled:   true,
						MountPath: path,
						Ephemeral: isEphemeral,
						SubPath:   subPath,
						ReadOnly:  readOnly,
					}
				}
			}
		}
	}

	// Extract envFrom for sidecar
	envFrom, ok, _ := unstructured.NestedSlice(container, "envFrom")
	if ok && len(envFrom) > 0 {
		for _, e := range envFrom {
			if envMap, ok := e.(map[string]interface{}); ok {
				if cmRef, ok, _ := unstructured.NestedMap(envMap, "configMapRef"); ok {
					if cmName, _, _ := unstructured.NestedString(cmRef, "name"); cmName != "" {
						if target, exists := envTracker[cmName]; exists {
							target.RefCount++
						} else {
							envTracker[cmName] = &EnvTarget{CompName: compName, SidecarName: sidecarName, RefCount: 1}
						}
					}
				}
				if secRef, ok, _ := unstructured.NestedMap(envMap, "secretRef"); ok {
					if secName, _, _ := unstructured.NestedString(secRef, "name"); secName != "" {
						if target, exists := envTracker[secName]; exists {
							target.RefCount++
						} else {
							envTracker[secName] = &EnvTarget{CompName: compName, SidecarName: sidecarName, RefCount: 1}
						}
					}
				}
			}
		}
	}
}


