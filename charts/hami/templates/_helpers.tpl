{{/*
Expand the name of the chart.
*/}}
{{- define "hami-vgpu.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "hami-vgpu.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Allow the release namespace to be overridden for multi-namespace deployments in combined charts
*/}}
{{- define "hami-vgpu.namespace" -}}
  {{- if .Values.namespaceOverride -}}
    {{- .Values.namespaceOverride -}}
  {{- else -}}
    {{- .Release.Namespace -}}
  {{- end -}}
{{- end -}}

{{/*
The app name for Scheduler
*/}}
{{- define "hami-vgpu.scheduler" -}}
{{- printf "%s-scheduler" ( include "hami-vgpu.fullname" . ) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
The app name for DevicePlugin
*/}}
{{- define "hami-vgpu.device-plugin" -}}
{{- printf "%s-device-plugin" ( include "hami-vgpu.fullname" . ) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
  The app name for MockDevicePlugin
  */}}
{{- define "hami-vgpu.mock-device-plugin" -}}
{{- printf "%s-mock-device-plugin" ( include "hami-vgpu.fullname" . ) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Whether HAMi-core is disabled for whole-GPU containers, as a quoted bool.
Defaults to true; a plain `default true` pipe would swallow an explicit false.
*/}}
{{- define "hami-vgpu.disableHAMiCoreForWholeGPU" -}}
{{- if or (not (hasKey .Values.devicePlugin.monitor "disableHAMiCoreForWholeGPU")) .Values.devicePlugin.monitor.disableHAMiCoreForWholeGPU -}}"true"{{- else -}}"false"{{- end -}}
{{- end -}}

{{/*
The tls secret name for Scheduler
*/}}
{{- define "hami-vgpu.scheduler.tls" -}}
{{- printf "%s-scheduler-tls" ( include "hami-vgpu.fullname" . ) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
The webhook name
*/}}
{{- define "hami-vgpu.scheduler.webhook" -}}
{{- printf "%s-webhook" ( include "hami-vgpu.fullname" . ) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "hami-vgpu.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "hami-vgpu.labels" -}}
helm.sh/chart: {{ include "hami-vgpu.chart" . }}
{{ include "hami-vgpu.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "hami-vgpu.selectorLabels" -}}
app.kubernetes.io/name: {{ include "hami-vgpu.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}


{{/*
    Resolve the tag for kubeScheduler.
*/}}
{{- define "resolvedKubeSchedulerTag" -}}
{{- if .Values.scheduler.kubeScheduler.image.tag }}
{{- .Values.scheduler.kubeScheduler.image.tag | trim -}}
{{- else }}
{{- include "strippedKubeVersion" . | trim -}}
{{- end }}
{{- end }}

{{/*
    Return the stripped Kubernetes version string by removing extra parts after semantic version number.
    v1.31.1+k3s1 -> v1.31.1
    v1.30.8-eks-2d5f260 -> v1.30.8
    v1.31.1 -> v1.31.1
*/}}
{{- define "strippedKubeVersion" -}}
{{ regexReplaceAll "^(v[0-9]+\\.[0-9]+\\.[0-9]+)(.*)$" .Capabilities.KubeVersion.Version "$1" }}
{{- end -}}

{{/*
    Return the version of the kube-scheduler the chart runs, as major.minor.
    It is read from the image tag, or from the cluster when the tag does not start with a version.
    v1.38.0-rc.0 -> 1.38
    v1.38.2@sha256:... -> 1.38
    latest -> the cluster version
*/}}
{{- define "hami-vgpu.kubeSchedulerVersion" -}}
{{- $pattern := "^v?[0-9]+\\.[0-9]+" -}}
{{- $version := regexFind $pattern (include "resolvedKubeSchedulerTag" .) -}}
{{- if not $version -}}
{{- $version = regexFind $pattern .Capabilities.KubeVersion.Version -}}
{{- end -}}
{{- trimPrefix "v" $version -}}
{{- end -}}

{{/*
  Per-component image tag takes precedence over global.imageTag (trimmed non-empty imageRoot.tag wins).
*/}}
{{- define "hami.imageTagOrGlobal" -}}
{{- $tag := .imageRoot.tag | default "" | toString | trim -}}
{{- $tag | default (and .global .global.imageTag) | default "" | toString | trim -}}
{{- end -}}

{{- define "hami.image" -}}
{{- $tag := include "hami.imageTagOrGlobal" . -}}
{{- include "common.images.image" (dict "imageRoot" .imageRoot "global" .global "tag" $tag) -}}
{{- end -}}

{{- define "hami.scheduler.kubeScheduler.image" -}}
{{ include "common.images.image" (dict "imageRoot" .Values.scheduler.kubeScheduler.image "global" .Values.global "tag" (include "resolvedKubeSchedulerTag" .)) }}
{{- end -}}

{{- define "hami.scheduler.extender.image" -}}
{{ include "hami.image" (dict "imageRoot" .Values.scheduler.extender.image "global" .Values.global) }}
{{- end -}}

{{- define "hami.devicePlugin.image" -}}
{{ include "hami.image" (dict "imageRoot" .Values.devicePlugin.image "global" .Values.global) }}
{{- end -}}

{{- define "hami.mockDevicePlugin.image" -}}
{{ include "common.images.image" (dict "imageRoot" .Values.mockDevicePlugin.image "global" .Values.global "tag" .Values.mockDevicePlugin.tag) }}
{{- end -}}

{{- define "hami.devicePlugin.monitor.image" -}}
{{ include "hami.image" (dict "imageRoot" .Values.devicePlugin.monitor.image "global" .Values.global) }}
{{- end -}}

{{- define "hami.scheduler.patch.new.image" -}}
{{ include "common.images.image" (dict "imageRoot" .Values.scheduler.patch.imageNew "global" .Values.global) }}
{{- end -}}

{{- define "hami.scheduler.extender.imagePullSecrets" -}}
{{- $images := list .Values.scheduler.extender.image -}}
{{- if .Values.scheduler.kubeScheduler.enabled -}}
{{- $images = append $images .Values.scheduler.kubeScheduler.image -}}
{{- end -}}
{{ include "common.images.pullSecrets" (dict "images" $images "global" .Values.global) }}
{{- end -}}

{{- define "hami.devicePlugin.imagePullSecrets" -}}
{{ include "common.images.pullSecrets" (dict "images" (list .Values.devicePlugin.image) "global" .Values.global) }}
{{- end -}}

{{/*
With an auto-detected driver root, the device plugin loads NVML from the driver
injected by the NVIDIA Container Toolkit. The host root is mounted only when a
CDI device list strategy needs to walk the host driver layout. The strategy can
also be overridden through extraArgs or extraEnvs, so check those too.
*/}}
{{- define "hami.devicePlugin.autoDriverRootHostMount" -}}
{{- $strategies := list (toString .Values.devicePlugin.deviceListStrategy) -}}
{{- $takeNext := false -}}
{{- range .Values.devicePlugin.extraArgs -}}
{{- $arg := toString . -}}
{{- if $takeNext -}}
{{- $strategies = append $strategies $arg -}}
{{- end -}}
{{- $takeNext = regexMatch "^--?device-list-strategy$" $arg -}}
{{- if regexMatch "^--?device-list-strategy=" $arg -}}
{{- $strategies = append $strategies $arg -}}
{{- end -}}
{{- end -}}
{{- range .Values.devicePlugin.extraEnvs -}}
{{- if eq (toString .name) "DEVICE_LIST_STRATEGY" -}}
{{- $strategies = append $strategies (toString .value) -}}
{{- end -}}
{{- end -}}
{{- if and (eq .Values.devicePlugin.nvidiaDriverRoot "auto") (contains "cdi-" (join "," $strategies)) -}}
true
{{- end -}}
{{- end -}}

{{/*
Returns a YAML list; read it with fromYamlArray.
*/}}
{{- define "hami.tracing.extraEnvNames" -}}
{{- $names := list -}}
{{- range .Values.tracing.extraEnvs -}}
{{- $names = append $names (toString .name) -}}
{{- end -}}
{{- toYaml $names -}}
{{- end -}}

{{/*
Tracing is on when tracing.otlpEndpoint is set. The endpoint can also be set
through OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT in
tracing.extraEnvs, so check those too.
*/}}
{{- define "hami.tracing.enabled" -}}
{{- $names := include "hami.tracing.extraEnvNames" . | fromYamlArray -}}
{{- if or .Values.tracing.otlpEndpoint (has "OTEL_EXPORTER_OTLP_ENDPOINT" $names) (has "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT" $names) -}}
true
{{- end -}}
{{- end -}}

{{- define "hami.scheduler.patch.new.imagePullSecrets" -}}
{{ include "common.images.pullSecrets" (dict "images" (list .Values.scheduler.patch.imageNew) "global" .Values.global) }}
{{- end -}}

{{/*
Get Kubernetes minor version as integer
*/}}
{{- define "hami-vgpu.k8sMinorVersion" -}}
{{- regexReplaceAll "[^0-9]" .Capabilities.KubeVersion.Minor "" | int -}}
{{- end -}}

{{/*
Check if K8s version >= 1.22 (uses KubeSchedulerConfiguration)
*/}}
{{- define "hami-vgpu.useNewSchedulerConfig" -}}
{{- ge (include "hami-vgpu.k8sMinorVersion" . | int) 22 -}}
{{- end -}}

{{/*
Managed resources list for scheduler extender
Returns a YAML list that can be used directly or converted to JSON via fromYaml | toJson
*/}}
{{- define "hami-vgpu.scheduler.managedResources" -}}
{{- $resources := list -}}
{{/* Core NVIDIA resources */}}
{{- $resources = append $resources (dict "name" .Values.devices.nvidia.resourceCountName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.nvidia.resourceMemoryName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.nvidia.resourceCoreName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.nvidia.resourceMemoryPercentageName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.nvidia.resourcePriorityName "ignoredByScheduler" true) -}}
{{/* MLU resources */}}
{{- $resources = append $resources (dict "name" .Values.devices.cambricon.resourceCountName "ignoredByScheduler" true) -}}
{{/* HCU resources. Explicit names override the names derived from resourcePrefix. */}}
{{- $resources = append $resources (dict "name" (include "hami-vgpu.hygon.resourceCountName" .) "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" (include "hami-vgpu.hygon.resourceMemoryName" .) "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" (include "hami-vgpu.hygon.resourceCoreName" .) "ignoredByScheduler" true) -}}
{{/* Metax resources */}}
{{- $resources = append $resources (dict "name" .Values.devices.metax.resourceCountName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.metax.resourceVCountName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.metax.resourceVCoreName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.metax.resourceVMemoryName "ignoredByScheduler" true) -}}
{{/* Ascend resources */}}
{{- if .Values.devices.ascend.enabled -}}
{{- range .Values.devices.ascend.customresources -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Mthreads resources */}}
{{- if .Values.devices.mthreads.enabled -}}
{{- range .Values.devices.mthreads.customresources -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Enflame resources */}}
{{- if .Values.devices.enflame.enabled -}}
{{- $standardResources := list .Values.devices.enflame.resourceNameDRSGCU .Values.devices.enflame.resourceNameGCUMemory .Values.devices.enflame.resourceNameGCUCore .Values.devices.enflame.resourceNameGCU -}}
{{- range (concat $standardResources (.Values.devices.enflame.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Kunlun resources */}}
{{- if .Values.devices.kunlun.enabled -}}
{{- $standardResources := list .Values.devices.kunlun.resourceCountName .Values.devices.kunlun.resourceVCountName .Values.devices.kunlun.resourceVMemoryName -}}
{{- range (concat $standardResources (.Values.devices.kunlun.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* AWS Neuron resources */}}
{{- range .Values.devices.awsneuron.customresources -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{/* Iluvatar resources */}}
{{- if .Values.devices.iluvatar.enabled -}}
{{- range .Values.devices.iluvatar.customresources -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Vastai resources */}}
{{- if .Values.devices.vastai.enabled -}}
{{- $standardResources := list .Values.devices.vastai.resourceCountName -}}
{{- range (concat $standardResources (.Values.devices.vastai.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Biren resources */}}
{{- if .Values.devices.biren.enabled -}}
{{- $standardResources := list .Values.devices.biren.resourceCountName -}}
{{- range (concat $standardResources (.Values.devices.biren.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Tecorigin resources */}}
{{- if .Values.devices.tecorigin.enabled -}}
{{- $standardResources := list .Values.devices.tecorigin.resourceCountName -}}
{{- range (concat $standardResources (.Values.devices.tecorigin.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{- end -}}
{{/* Google TPU resources. GKE publishes the real chip count of a node, so
     kube-scheduler keeps its node-fit check for them. That check also counts
     the Pods another scheduler placed, which the extender does not see. */}}
{{- if .Values.devices.googletpu.enabled -}}
{{- $standardResources := list .Values.devices.googletpu.resourceCountName -}}
{{- range (concat $standardResources (.Values.devices.googletpu.customresources | default (list)) | uniq) -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" false) -}}
{{- end -}}
{{- end -}}
{{/* AMD resources */}}
{{- $resources = append $resources (dict "name" .Values.devices.amd.resourceMemoryPercentageName "ignoredByScheduler" true) -}}
{{- range .Values.devices.amd.customresources -}}
{{- $resources = append $resources (dict "name" . "ignoredByScheduler" true) -}}
{{- end -}}
{{/* Remote GPU (lupine) resources. A client pod requests these on a node that
     owns no GPU, so ignoredByScheduler is what keeps that node a candidate:
     kube-scheduler skips the node-fit check and leaves placement to the
     extender, which still gets called because the resource is listed here.
     Both names come straight from the values the device config uses, so
     renaming a resource cannot leave it off this list and silently reinstate
     the node-fit check that rejects every GPU-less node. */}}
{{- if .Values.devices.remotegpu.enabled -}}
{{- $resources = append $resources (dict "name" .Values.devices.remotegpu.resourceCountName "ignoredByScheduler" true) -}}
{{- $resources = append $resources (dict "name" .Values.devices.remotegpu.resourceMemoryName "ignoredByScheduler" true) -}}
{{- end -}}
{{- toYaml $resources -}}
{{- end -}}

{{/* Resolve the Ascend default mode while accepting the released legacy core flag. */}}
{{- define "hami-vgpu.ascendVnpuMode" -}}
{{- $ascend := .Values.devices.ascend -}}
{{- if and (hasKey $ascend "hamiVnpuCore") (not (kindIs "bool" $ascend.hamiVnpuCore)) -}}
  {{- fail "devices.ascend.hamiVnpuCore must be a boolean; use devices.ascend.hamiVnpuMode instead" -}}
{{- end -}}
{{- $mode := "" -}}
{{- if ne $ascend.hamiVnpuMode nil -}}
  {{- if not (kindIs "string" $ascend.hamiVnpuMode) -}}
    {{- fail "devices.ascend.hamiVnpuMode must be a string: template, hami-core (or hamiCore), or enpu" -}}
  {{- end -}}
  {{- $mode = lower (trim $ascend.hamiVnpuMode) -}}
{{- end -}}
{{- if eq $mode "" -}}
  {{- $mode = ternary "hami-core" "template" ($ascend.hamiVnpuCore | default false) -}}
{{- else if eq $mode "hamicore" -}}
  {{- $mode = "hami-core" -}}
{{- end -}}
{{- if not (has $mode (list "template" "hami-core" "enpu")) -}}
  {{- fail (printf "devices.ascend.hamiVnpuMode must be template, hami-core (or hamiCore), or enpu, got %q" $ascend.hamiVnpuMode) -}}
{{- end -}}
{{- $mode -}}
{{- end -}}

{{/* Keep the policy aliases in sync with validENPUPolicy in pkg/device/ascend/device.go. */}}
{{- define "hami-vgpu.ascendEnpuPolicy" -}}
{{- $value := .Values.devices.ascend.enpuPolicy -}}
{{- $policy := "" -}}
{{- if ne $value nil -}}
  {{- $policy = toString $value -}}
{{- end -}}
{{- $normalized := lower (trim $policy) -}}
{{- if eq $normalized "" -}}
  {{- $policy = "elastic" -}}
{{- else if not (has $normalized (list "1" "fixed" "fixed-share" "fixed_share" "2" "elastic" "3" "best-effort" "best_effort" "besteffort")) -}}
  {{- fail (printf "devices.ascend.enpuPolicy: invalid ENPU scheduling policy %q (expected fixed-share, elastic, best-effort, or a supported alias)" $policy) -}}
{{- end -}}
{{- $policy -}}
{{- end -}}

{{/*
hygon resource prefix. Empty means hcu. The value is one lowercase alphanumeric
token and must contain "cu". Device plugin must advertise the same prefix.
*/}}
{{- define "hami-vgpu.hygon.prefix" -}}
{{- $prefix := .Values.devices.hygon.resourcePrefix | default "hcu" | toString | trim -}}
{{- if or (not (regexMatch "^[a-z0-9]+$" $prefix)) (not (contains "cu" $prefix)) -}}
{{- fail (printf "devices.hygon.resourcePrefix %q must match ^[a-z0-9]+$ and contain \"cu\"" $prefix) -}}
{{- end -}}
{{- $prefix -}}
{{- end -}}

{{/*
Hygon resource names. Unset values follow resourcePrefix. The historical
defaults hygon.com/hcunum, hcumem, and hcucores are also unset when the prefix
is not hcu. Any other explicit value is kept.
*/}}
{{- define "hami-vgpu.hygon.resourceCountName" -}}
{{- $prefix := include "hami-vgpu.hygon.prefix" . -}}
{{- $name := .Values.devices.hygon.resourceCountName | default "" | toString | trim -}}
{{- if or (eq $name "") (and (ne $prefix "hcu") (eq $name "hygon.com/hcunum")) -}}
{{- printf "hygon.com/%snum" $prefix -}}
{{- else -}}
{{- $name -}}
{{- end -}}
{{- end -}}

{{- define "hami-vgpu.hygon.resourceMemoryName" -}}
{{- $prefix := include "hami-vgpu.hygon.prefix" . -}}
{{- $name := .Values.devices.hygon.resourceMemoryName | default "" | toString | trim -}}
{{- if or (eq $name "") (and (ne $prefix "hcu") (eq $name "hygon.com/hcumem")) -}}
{{- printf "hygon.com/%smem" $prefix -}}
{{- else -}}
{{- $name -}}
{{- end -}}
{{- end -}}

{{- define "hami-vgpu.hygon.resourceCoreName" -}}
{{- $prefix := include "hami-vgpu.hygon.prefix" . -}}
{{- $name := .Values.devices.hygon.resourceCoreName | default "" | toString | trim -}}
{{- if or (eq $name "") (and (ne $prefix "hcu") (eq $name "hygon.com/hcucores")) -}}
{{- printf "hygon.com/%scores" $prefix -}}
{{- else -}}
{{- $name -}}
{{- end -}}
{{- end -}}

{{- define "hami-vgpu.validateValues" -}}
{{/* Reject obsolete paths by presence, including explicit zero, false and empty values. */}}
{{- $removedFields := dict
  "resourceName" "devices.nvidia.resourceCountName"
  "resourceMem" "devices.nvidia.resourceMemoryName"
  "resourceMemPercentage" "devices.nvidia.resourceMemoryPercentageName"
  "resourceCores" "devices.nvidia.resourceCoreName"
  "resourcePriority" "devices.nvidia.resourcePriorityName"
  "mluResourceName" "devices.cambricon.resourceCountName"
  "mluResourceMem" "devices.cambricon.resourceMemoryName"
  "mluResourceCores" "devices.cambricon.resourceCoreName"
  "dcuResourceName" "devices.hygon.resourceCountName"
  "dcuResourceMem" "devices.hygon.resourceMemoryName"
  "dcuResourceCores" "devices.hygon.resourceCoreName"
  "hcuResourceName" "devices.hygon.resourceCountName"
  "hcuResourceMem" "devices.hygon.resourceMemoryName"
  "hcuResourceCores" "devices.hygon.resourceCoreName"
  "metaxResourceName" "devices.metax.resourceVCountName"
  "metaxResourceCore" "devices.metax.resourceVCoreName"
  "metaxResourceMem" "devices.metax.resourceVMemoryName"
  "metaxsGPUTopologyAware" "devices.metax.sgpuTopologyAware"
  "enflameResourceNameDRSGCU" "devices.enflame.resourceNameDRSGCU"
  "enflameResourceNameGCUMemory" "devices.enflame.resourceNameGCUMemory"
  "enflameResourceNameGCUCore" "devices.enflame.resourceNameGCUCore"
  "kunlunResourceName" "devices.kunlun.resourceCountName"
  "kunlunResourceVCountName" "devices.kunlun.resourceVCountName"
  "kunlunResourceVMemoryName" "devices.kunlun.resourceVMemoryName"
  "vastaiResourceName" "devices.vastai.resourceCountName"
  "birenResourceName" "devices.biren.resourceCountName"
  "devicePlugin.deviceSplitCount" "devices.nvidia.deviceSplitCount"
  "devicePlugin.deviceMemoryScaling" "devices.nvidia.deviceMemoryScaling"
  "devicePlugin.deviceCoreScaling" "devices.nvidia.deviceCoreScaling"
  "devicePlugin.preConfiguredDeviceMemory" "devices.nvidia.preConfiguredDeviceMemory"
  "devicePlugin.enableNumaTopology" "devices.nvidia.enableNumaTopology"
  "devicePlugin.runtimeClassName" "devices.nvidia.runtimeClassName"
  "devicePlugin.createRuntimeClass" "devices.nvidia.createRuntimeClass"
  "devices.ascend.enpu" "devices.ascend.hamiVnpuMode (template, hami-core, or enpu)"
  "devicePlugin.numaRefit.tlsInsecure" "caFile or caSecret"
  "scheduler.patch.image" "scheduler.patch.imageNew"
-}}
{{- $errors := list -}}
{{- range $old, $new := $removedFields -}}
  {{- $value := $.Values -}}
  {{- $present := true -}}
  {{- range $part := splitList "." $old -}}
    {{- if not (and (kindIs "map" $value) (hasKey $value $part)) -}}
      {{- $present = false -}}
      {{- break -}}
    {{- end -}}
    {{- $value = index $value $part -}}
  {{- end -}}
  {{- if $present -}}
    {{- $errors = append $errors (printf "%s has been removed; use %s instead" $old $new) -}}
  {{- end -}}
{{- end -}}
{{- if $errors -}}
  {{- fail (printf "Removed configuration fields:\n%s" (join "\n" $errors)) -}}
{{- end -}}
{{/* Validate values even when device-config.content overrides the generated config. */}}
{{- $_ := include "hami-vgpu.ascendVnpuMode" . -}}
{{- $_ := include "hami-vgpu.ascendEnpuPolicy" . -}}
{{- $count := .Values.devices.ascend.deviceSplitCount -}}
{{- $integer := int64 $count -}}
{{- $numeric := has (kindOf $count) (list "int" "int64" "float64") -}}
{{- if not (and $numeric (gt $integer 0) (eq (float64 $count) (float64 $integer))) -}}
  {{- fail "devices.ascend.deviceSplitCount must be a positive integer" -}}
{{- end -}}
{{- $permits := .Values.devicePlugin.hostPIDBroker.driverAdmissionPermits -}}
{{- $permitsInteger := int64 $permits -}}
{{- if or (ne (toString $permitsInteger) (toString $permits))
  (not (or (eq $permitsInteger 0) (and (ge $permitsInteger 2) (le $permitsInteger 64)))) -}}
  {{- fail "devicePlugin.hostPIDBroker.driverAdmissionPermits must be 0 or an integer from 2 through 64" -}}
{{- end -}}
{{- $maxHold := .Values.devicePlugin.hostPIDBroker.driverAdmissionMaxHoldSeconds -}}
{{- $maxHoldInteger := int64 $maxHold -}}
{{- if or (ne (toString $maxHoldInteger) (toString $maxHold))
  (lt $maxHoldInteger 1) (gt $maxHoldInteger 3600) -}}
  {{- fail "devicePlugin.hostPIDBroker.driverAdmissionMaxHoldSeconds must be an integer from 1 through 3600" -}}
{{- end -}}
{{- with .Values.tracing.otlpEndpoint -}}
  {{- if not (regexMatch "^https?://" (toString .)) -}}
    {{- fail "tracing.otlpEndpoint must start with http:// or https://" -}}
  {{- end -}}
{{- end -}}
{{/* An endpoint read with valueFrom is not known here, so only a value is checked. */}}
{{- range .Values.tracing.extraEnvs -}}
  {{- if and (has (toString .name) (list "OTEL_EXPORTER_OTLP_ENDPOINT" "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) .value -}}
    {{- if not (regexMatch "^https?://" (toString .value)) -}}
      {{- fail (printf "%s in tracing.extraEnvs must start with http:// or https://" .name) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $_ := include "hami-vgpu.hygon.prefix" . -}}
{{/* Before 1.38, kube-scheduler ends a preemption for extender-managed resources
     before it calls the extender, so the preempt verb has no effect. */}}
{{- if and .Values.devicePlugin.enabled .Values.devicePlugin.numaRefit.enabled -}}
  {{- $hasAutoSchedulerCA := and .Values.scheduler.admissionWebhook.enabled (or .Values.scheduler.patch.enabled .Values.scheduler.certManager.enabled) -}}
  {{- if and (not .Values.devicePlugin.numaRefit.schedulerEndpoint) (not .Values.devicePlugin.numaRefit.caFile) (not .Values.devicePlugin.numaRefit.caSecret) (not $hasAutoSchedulerCA) -}}
    {{- fail "devicePlugin.numaRefit.enabled requires caFile, caSecret, schedulerEndpoint, or chart-managed scheduler TLS" -}}
  {{- end -}}
{{- end -}}
{{- if and .Values.scheduler.kubeScheduler.enabled .Values.scheduler.preemption.enabled -}}
  {{- $version := include "hami-vgpu.kubeSchedulerVersion" . -}}
  {{- $parts := splitList "." $version -}}
  {{- $major := index $parts 0 | int -}}
  {{- $minor := index $parts 1 | int -}}
  {{- if or (lt $major 1) (and (eq $major 1) (lt $minor 38)) -}}
    {{- fail (printf "scheduler.preemption.enabled requires kube-scheduler 1.38 or later, got %s" $version) -}}
  {{- end -}}
{{- end -}}
{{- if not (kindIs "map" .Values.scheduler.topology) -}}
  {{- fail "scheduler.topology must be an object with tierLabels, mode, and scoreWeight" -}}
{{- end -}}
{{- $topologyMode := lower (trim (toString .Values.scheduler.topology.mode)) -}}
{{- if not (has $topologyMode (list "hard" "soft")) -}}
  {{- fail (printf "scheduler.topology.mode must be hard or soft, got %q" .Values.scheduler.topology.mode) -}}
{{- end -}}
{{- $topologyWeight := .Values.scheduler.topology.scoreWeight -}}
{{- $topologyWeightNumeric := has (kindOf $topologyWeight) (list "int" "int64" "float64") -}}
{{- if or (not $topologyWeightNumeric) (lt (float64 $topologyWeight) 0.0) -}}
  {{- fail (printf "scheduler.topology.scoreWeight must be a finite number greater than or equal to 0, got %v" $topologyWeight) -}}
{{- end -}}
{{- end -}}
