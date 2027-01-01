{{/* vim: set filetype=mustache: */}}
{{- /* Fail messages are shown to users, so keep each one short (under 1,000 characters): the value path, what is
       wrong, and how to fix it. */}}
{{/*
Expand the name of the chart.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "csiDriverImageName" -}}
{{ include "renderImageName" (dict "image" .Values.image "eksImage" "/eks/aws-s3-csi-driver" "isEKSAddon" .Values.isEKSAddon ) }}
{{- end -}}

{{- define "nodeDriverRegistrarImageName" -}}
{{ include "renderImageName" (dict "image" .Values.sidecars.nodeDriverRegistrar.image "eksImage" "/eks/csi-node-driver-registrar" "isEKSAddon" .Values.isEKSAddon ) }}
{{- end -}}

{{- define "livenessProbeImageName" -}}
{{ include "renderImageName" (dict "image" .Values.sidecars.livenessProbe.image "eksImage" "/eks/livenessprobe" "isEKSAddon" .Values.isEKSAddon ) }}
{{- end -}}

{{- define "renderImageName" -}}
{{ printf "%s%s:%s" (default "" .image.containerRegistry) (ternary .image.repository .eksImage (empty .isEKSAddon)) .image.tag }}
{{- end -}}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Common labels
*/}}
{{- define "aws-mountpoint-s3-csi-driver.labels" -}}
{{ include "aws-mountpoint-s3-csi-driver.selectorLabels" . }}
{{- if ne .Release.Name "kustomize" }}
{{- if empty .Values.isEKSAddon }}
helm.sh/chart: {{ include "aws-mountpoint-s3-csi-driver.chart" . }}
{{- end }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/component: csi-driver
app.kubernetes.io/managed-by: {{ ternary .Release.Service "EKS" (empty .Values.isEKSAddon) }}
{{- end }}
{{- if .Values.customLabels }}
{{ toYaml .Values.customLabels }}
{{- end }}
{{- end -}}

{{/*
Common selector labels
*/}}
{{- define "aws-mountpoint-s3-csi-driver.selectorLabels" -}}
app.kubernetes.io/name: {{ include "aws-mountpoint-s3-csi-driver.name" . }}
{{- if ne .Release.Name "kustomize" }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
{{- end -}}

{{/*
Convert the `--extra-tags` command line arg from a map.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.extra-volume-tags" -}}
{{- $result := dict "pairs" (list) -}}
{{- range $key, $value := .Values.controller.extraVolumeTags -}}
{{- $noop := printf "%s=%v" $key $value | append $result.pairs | set $result "pairs" -}}
{{- end -}}
{{- if gt (len $result.pairs) 0 -}}
{{- printf "- \"--extra-tags=%s\"" (join "," $result.pairs) -}}
{{- end -}}
{{- end -}}

{{/*
Determine if running on OpenShift (incl. ROSA)
*/}}
{{- define "aws-mountpoint-s3-csi-driver.isOpenShift" -}}
{{- $isOpenShift := .Values.isOpenShift -}}
{{- if eq $isOpenShift nil -}}
{{- $isOpenShift = .Capabilities.APIVersions.Has "security.openshift.io/v1/SecurityContextConstraints" -}}
{{- end -}}
{{- $isOpenShift -}}
{{- end -}}

{{/*
Best-effort parse of a Kubernetes quantity (e.g. "2Gi", "500M", "1.5Gi") into a byte count.
Returns "" for forms it does not understand, so callers can skip rather than misjudge.
Suffixes follow the quantity spec at https://kubernetes.io/docs/reference/kubernetes-api/common-definitions/quantity/
*/}}
{{- define "aws-mountpoint-s3-csi-driver.quantityBytes" -}}
{{- $value := toString . -}}
{{- if regexMatch `^[0-9]+(\.[0-9]+)?([eE]\+?[0-9]+|Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E)?$` $value -}}
{{- $suffix := regexFind `[A-Za-z]+$` $value -}}
{{- $number := trimSuffix $suffix $value | float64 -}}
{{- $multiplier := 1.0 -}}
{{- if $suffix -}}
{{- $multiplier = get (dict
      "Ki" 1024.0 "Mi" 1048576.0 "Gi" 1073741824.0
      "Ti" 1099511627776.0 "Pi" 1125899906842624.0 "Ei" 1152921504606846976.0
      "k" 1000.0 "M" 1000000.0 "G" 1000000000.0
      "T" 1000000000000.0 "P" 1000000000000000.0 "E" 1000000000000000000.0) $suffix -}}
{{- end -}}
{{- printf "%.0f" (mulf $number $multiplier) -}}
{{- end -}}
{{- end -}}

{{/*
Renders a nodeSelector value as a string, since node labels are strings and YAML reads true or 1 as a bool or a
number. null becomes "", which is how Kubernetes reads it.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.labelValue" -}}
{{- if kindIs "string" . }}{{ . }}{{ else if not (kindIs "invalid" .) }}{{ toJson . }}{{ end }}
{{- end }}

{{/*
Returns a pair's nodeSelector and affinity as JSON, with nodeSelector values as rendered, so two pairs can be compared.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.placement" -}}
{{- $selector := dict }}
{{- range $k, $v := .nodeSelector }}{{- $_ := set $selector $k (include "aws-mountpoint-s3-csi-driver.labelValue" $v) }}{{- end }}
{{- toJson (dict "nodeSelector" $selector "affinity" (.affinity | default dict)) }}
{{- end }}

{{/*
The chart's default node.affinity in values.yaml, so the chart can tell when it is left unchanged. Keep the two the same.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.defaultNodeAffinity" -}}
nodeAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    nodeSelectorTerms:
      - matchExpressions:
          - {key: eks.amazonaws.com/compute-type, operator: NotIn, values: [fargate, hybrid, auto]}
      - matchExpressions:
          - {key: eks.amazonaws.com/compute-type, operator: In, values: [auto]}
          - {key: karpenter.sh/nodepool, operator: NotIn, values: [system]}
{{- end }}

{{/*
Returns, as JSON {"pairs": [...]}, every CSI node and Mountpoint Runner pair to render: the default pair from node and mountpointRunner,
then one pair per additionalDaemonSets entry. An entry copies node and mountpointRunner, except node's placement.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.daemonsetPairs" -}}
{{- $base := omit .Values.node "nodeSelector" "affinity" }}
{{- $runner := .Values.mountpointRunner | default dict }}
{{- $pairs := list (dict "name" "" "where" "mountpointRunner" "node" .Values.node "mountpointRunner" $runner) }}
{{- $placements := list (include "aws-mountpoint-s3-csi-driver.placement" .Values.node) }}
{{- /* Skip entries set to null, which is how Helm removes a value set in another values file. */}}
{{- $entries := dict }}
{{- range $name, $entry := .Values.additionalDaemonSets | default dict }}
{{- if not (kindIs "invalid" $entry) }}{{- $_ := set $entries $name $entry }}{{- end }}
{{- end }}
{{- range $name := keys $entries | sortAlpha }}
{{- $entry := get $entries $name }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $name) }}
{{- fail (printf "additionalDaemonSets: name %q must be lowercase letters, numbers and '-', and start and end with a letter or number, since it names the entry's DaemonSets" $name) }}
{{- end }}
{{- range $key, $_ := $entry }}
{{- if not (has $key (list "node" "mountpointRunner")) }}
{{- fail (printf "additionalDaemonSets.%s.%s: an entry only takes node and mountpointRunner, which override the top-level node and mountpointRunner values" $name $key) }}
{{- end }}
{{- end }}
{{- $entryNode := $entry.node | default dict }}
{{- range $key := list "serviceAccount" }}
{{- if hasKey $entryNode $key }}
{{- fail (printf "additionalDaemonSets.%s.node.%s: set it on node instead, since the chart applies it to every CSI node" $name $key) }}
{{- end }}
{{- end }}
{{- if not (or $entryNode.nodeSelector $entryNode.affinity) }}
{{- fail (printf "additionalDaemonSets.%s.node: nodeSelector or affinity is required, since an entry doesn't copy node's placement and would otherwise run on every node" $name) }}
{{- end }}
{{- $placement := include "aws-mountpoint-s3-csi-driver.placement" $entryNode }}
{{- if has $placement $placements }}
{{- fail (printf "additionalDaemonSets.%s.node selects the same nodes as the top-level node or another entry, so every node it matches would run two CSI nodes" $name) }}
{{- end }}
{{- $placements = append $placements $placement }}
{{- $entryRunner := $entry.mountpointRunner | default dict }}
{{- $pairRunner := mustMergeOverwrite (deepCopy $runner) (deepCopy $entryRunner) }}
{{- /* An entry's cache replaces the default cache instead of merging with it. cache: null means no cache. */}}
{{- if hasKey $entryRunner "cache" }}
{{- $_ := unset $pairRunner "cache" }}
{{- if not (kindIs "invalid" $entryRunner.cache) }}{{- $_ := set $pairRunner "cache" (deepCopy $entryRunner.cache) }}{{- end }}
{{- end }}
{{- $pairs = append $pairs (dict "name" $name "where" (printf "additionalDaemonSets.%s.mountpointRunner" $name)
    "node" (mustMergeOverwrite (deepCopy $base) (deepCopy $entryNode)) "mountpointRunner" $pairRunner) }}
{{- end }}
{{- $defaultAffinity := include "aws-mountpoint-s3-csi-driver.defaultNodeAffinity" . | fromYaml }}
{{- $unchanged := or (not .Values.node.affinity) (eq (toJson .Values.node.affinity) (toJson $defaultAffinity)) }}
{{- if and $entries (not .Values.node.nodeSelector) $unchanged }}
{{- fail "additionalDaemonSets needs the default s3-csi-node and s3-csi-mountpoint-runner kept off the entries' nodes: set node.nodeSelector or change node.affinity. Without that they run on every node, so every node an entry matches would run two CSI nodes" }}
{{- end }}
{{- range $pair := $pairs }}
{{- /* Check the raw value: int turns anything that isn't a whole number into 0, which means no limit. */}}
{{- if not (regexMatch "^[0-9]+$" (toString $pair.mountpointRunner.maxVolumesPerNode)) }}
{{- fail (printf "%s.maxVolumesPerNode must be a whole number >= 0, got %v" $pair.where $pair.mountpointRunner.maxVolumesPerNode) }}
{{- end }}
{{- end }}
{{- toJson (dict "pairs" $pairs) }}
{{- end }}

{{/*
Whether to deploy the controller. In V3 it only cleans up what V2 Mountpoint Pods leave behind after an upgrade, so it
follows supportLegacyPodMounts, the V2-to-V3 transition setting.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.deployController" -}}
{{- if .Values.supportLegacyPodMounts -}}true{{- end -}}
{{- end -}}

{{/*
Whether the controller removes V2's headroom scheduling gate. V2's headroom feature is part of what V2 leaves behind, so
this needs supportLegacyPodMounts as well as experimental.reserveHeadroomForMountpointPods.
*/}}
{{- define "aws-mountpoint-s3-csi-driver.removeHeadroomGate" -}}
{{- if and .Values.supportLegacyPodMounts .Values.experimental.reserveHeadroomForMountpointPods -}}true{{- end -}}
{{- end -}}
