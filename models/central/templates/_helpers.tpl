{{/*
Expand the name of the chart.
*/}}
{{- define "chart-model-multi.name" -}}
{{- if .Values.nameOverride }}
{{- .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- else if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else if eq .Chart.Name "central" }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "chart-model-multi.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if or (eq $name "central") (contains $name .Release.Name) }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "chart-model-multi.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "chart-model-multi.labels" -}}
helm.sh/chart: {{ include "chart-model-multi.chart" . }}
{{ include "chart-model-multi.selectorLabels" . }}
{{- $appVersion := default .Chart.AppVersion .Values.appVersion }}
{{- if $appVersion }}
app.kubernetes.io/version: {{ $appVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "chart-model-multi.selectorLabels" -}}
app.kubernetes.io/name: {{ include "chart-model-multi.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Component-specific selector labels
*/}}
{{- define "chart-model-multi.component.selectorLabels" -}}
{{ include "chart-model-multi.selectorLabels" .context }}
app.kubernetes.io/component: {{ include "chart-model-multi.componentname" (dict "context" .context "component" .component) }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "chart-model-multi.serviceAccountName" -}}
{{- $default := (include "chart-model-multi.fullname" .) }}
{{- with .Values.serviceAccount }}
{{- if .create }}
{{- default $default .name }}
{{- else }}
{{- default "default" .name }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Component-specific labels
*/}}
{{- define "chart-model-multi.component.labels" -}}
{{ include "chart-model-multi.labels" .context }}
app.kubernetes.io/component: {{ include "chart-model-multi.componentname" (dict "context" .context "component" .component) }}
{{- if and .context.Values.deploys (hasKey .context.Values.deploys .component) }}
{{- with (index .context.Values.deploys .component).labels }}
{{ toYaml . }}
{{- end }}
{{- else if and .context.Values.cronjobs (hasKey .context.Values.cronjobs .component) }}
{{- with (index .context.Values.cronjobs .component).labels }}
{{ toYaml . }}
{{- end }}
{{- else if and .context.Values.jobs (hasKey .context.Values.jobs .component) }}
{{- with (index .context.Values.jobs .component).labels }}
{{ toYaml . }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Component-specific annotations
*/}}
{{- define "chart-model-multi.component.annotations" -}}
{{- if and .context.Values.deploys (hasKey .context.Values.deploys .component) }}
{{- with (index .context.Values.deploys .component).annotations }}
{{ toYaml . }}
{{- end }}
{{- else if and .context.Values.cronjobs (hasKey .context.Values.cronjobs .component) }}
{{- with (index .context.Values.cronjobs .component).annotations }}
{{ toYaml . }}
{{- end }}
{{- else if and .context.Values.jobs (hasKey .context.Values.jobs .component) }}
{{- with (index .context.Values.jobs .component).annotations }}
{{ toYaml . }}
{{- end }}
{{- end }}
{{- end }}



{{/*
Create a default fully qualified component name.
We truncate at 63 chars because some Kubernetes name fields are limited to this.
If component name is the same as the fullname or chart name, it omits the suffix to avoid duplication (e.g. identifica-identifica).
*/}}
{{- define "chart-model-multi.componentname" -}}
{{- $fullname := include "chart-model-multi.fullname" .context -}}
{{- $name := include "chart-model-multi.name" .context -}}
{{- if or (eq .component $fullname) (eq .component $name) -}}
{{- $fullname | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" $fullname .component | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
Default image tag fallback (avoids using the central chart's AppVersion as an app image tag)
*/}}
{{- define "chart-model-multi.defaultImageTag" -}}
{{- if .Values.appVersion -}}
{{- .Values.appVersion -}}
{{- else if eq .Chart.Name "central" -}}
latest
{{- else -}}
{{- .Chart.AppVersion -}}
{{- end -}}
{{- end -}}

{{/*
Safely load a file from chart/files/ (fails fast when using central OCI chart without inline content)
*/}}
{{- define "chart-model-multi.getFile" -}}
{{- $content := .context.Files.Get (printf "files/%s" .filename) -}}
{{- if and (not $content) (eq .context.Chart.Name "central") -}}
{{- fail (printf "File 'files/%s' not found in central chart. When using the central chart, set inline 'content:' in values.yaml (or mount via VSO)." .filename) -}}
{{- end -}}
{{- $content -}}
{{- end -}}

{{/*
Validate workloads and containers against the allowedWorkloads allowlist in values
*/}}
{{- define "chart-model-multi.validateWorkloads" -}}
{{- $appName := include "chart-model-multi.name" . -}}
{{- $gov := .Values.allowedWorkloads | default .Values.workloadGovernance | default dict -}}
{{- if and $gov (or (hasKey $gov "deploys") (hasKey $gov "cronjobs") (hasKey $gov "jobs")) }}
  {{- /* 1. Validate Deployments */}}
  {{- if hasKey $gov "deploys" }}
    {{- $allowedDeploys := list -}}
    {{- $isMap := kindIs "map" $gov.deploys -}}
    {{- if $isMap }}
      {{- $allowedDeploys = keys $gov.deploys -}}
    {{- else }}
      {{- $allowedDeploys = $gov.deploys | default list -}}
    {{- end }}
    {{- range $compName, $comp := .Values.deploys }}
      {{- if and $comp (ne $comp.enabled false) }}
      {{- if not (has $compName $allowedDeploys) }}
        {{- fail (printf "\n[SECURITY VIOLATION] Deployment '%s' is not authorized in chart '%s'. Authorized deployments: %v\n" $compName $appName $allowedDeploys) }}
      {{- end }}
      {{- if $isMap }}
        {{- $depGov := index $gov.deploys $compName | default dict }}
        {{- if and $depGov (kindIs "map" $depGov) }}
          {{- $allowedInits := index $depGov "initContainers" | default list }}
          {{- range $initName, $initConf := $comp.initContainers }}
            {{- if and $initConf (ne $initConf.enabled false) }}
            {{- if not (has $initName $allowedInits) }}
              {{- fail (printf "\n[SECURITY VIOLATION] InitContainer '%s' is not authorized in deployment '%s' of chart '%s'. Authorized initContainers: %v\n" $initName $compName $appName $allowedInits) }}
            {{- end }}
            {{- end }}
          {{- end }}
          {{- $allowedExtras := index $depGov "extraContainers" | default list }}
          {{- range $extraName, $extraConf := $comp.extraContainers }}
            {{- if and $extraConf (ne $extraConf.enabled false) }}
            {{- if not (has $extraName $allowedExtras) }}
              {{- fail (printf "\n[SECURITY VIOLATION] ExtraContainer (sidecar) '%s' is not authorized in deployment '%s' of chart '%s'. Authorized extraContainers: %v\n" $extraName $compName $appName $allowedExtras) }}
            {{- end }}
            {{- end }}
          {{- end }}
        {{- end }}
      {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
  {{- /* 2. Validate CronJobs */}}
  {{- if hasKey $gov "cronjobs" }}
    {{- $allowedCronjobs := list -}}
    {{- $isCronMap := kindIs "map" $gov.cronjobs -}}
    {{- if $isCronMap }}
      {{- $allowedCronjobs = keys $gov.cronjobs -}}
    {{- else }}
      {{- $allowedCronjobs = $gov.cronjobs | default list -}}
    {{- end }}
    {{- range $compName, $comp := .Values.cronjobs }}
      {{- if and $comp (ne $comp.enabled false) }}
      {{- if not (has $compName $allowedCronjobs) }}
        {{- fail (printf "\n[SECURITY VIOLATION] CronJob '%s' is not authorized in chart '%s'. Authorized cronjobs: %v\n" $compName $appName $allowedCronjobs) }}
      {{- end }}
      {{- if $isCronMap }}
        {{- $cronGov := index $gov.cronjobs $compName | default dict }}
        {{- if and $cronGov (kindIs "map" $cronGov) }}
          {{- $allowedInits := index $cronGov "initContainers" | default list }}
          {{- range $initName, $initConf := $comp.initContainers }}
            {{- if and $initConf (ne $initConf.enabled false) }}
            {{- if not (has $initName $allowedInits) }}
              {{- fail (printf "\n[SECURITY VIOLATION] InitContainer '%s' is not authorized in cronjob '%s' of chart '%s'. Authorized initContainers: %v\n" $initName $compName $appName $allowedInits) }}
            {{- end }}
            {{- end }}
          {{- end }}
          {{- $allowedExtras := index $cronGov "extraContainers" | default list }}
          {{- range $extraName, $extraConf := $comp.extraContainers }}
            {{- if and $extraConf (ne $extraConf.enabled false) }}
            {{- if not (has $extraName $allowedExtras) }}
              {{- fail (printf "\n[SECURITY VIOLATION] ExtraContainer (sidecar) '%s' is not authorized in cronjob '%s' of chart '%s'. Authorized extraContainers: %v\n" $extraName $compName $appName $allowedExtras) }}
            {{- end }}
            {{- end }}
          {{- end }}
        {{- end }}
      {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
  {{- /* 3. Validate Jobs */}}
  {{- if hasKey $gov "jobs" }}
    {{- $allowedJobs := list -}}
    {{- if kindIs "map" $gov.jobs }}
      {{- $allowedJobs = keys $gov.jobs -}}
    {{- else }}
      {{- $allowedJobs = $gov.jobs | default list -}}
    {{- end }}
    {{- range $compName, $comp := .Values.jobs }}
      {{- if and $comp (ne $comp.enabled false) }}
      {{- if not (has $compName $allowedJobs) }}
        {{- fail (printf "\n[SECURITY VIOLATION] Job '%s' is not authorized in chart '%s'. Authorized jobs: %v\n" $compName $appName $allowedJobs) }}
      {{- end }}
      {{- end }}
    {{- end }}
  {{- end }}
{{- end }}
{{- end }}
