{{/*
The name of everything here: the release's, with the chart's where it lacks it. It leaves room for
the longest suffix in a name of 63 characters.
*/}}
{{- define "oom-reporter.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 40 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 40 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
The name of what is not in the release's namespace, which another release of this name shares. A
namespace's name has no dot in it, so no two of them make one.
*/}}
{{- define "oom-reporter.sharedName" -}}
{{- printf "%s.%s" .Release.Namespace (include "oom-reporter.fullname" .) -}}
{{- end -}}

{{/*
The service accounts. Grants and policies both take their names from here.
*/}}
{{- define "oom-reporter.agentName" -}}{{ include "oom-reporter.fullname" . }}-agent{{- end -}}
{{- define "oom-reporter.controllerName" -}}{{ include "oom-reporter.fullname" . }}-controller{{- end -}}

{{/*
A service account as the API server names its user. Pass (list . "oom-reporter.agentName").
*/}}
{{- define "oom-reporter.username" -}}
{{- $root := index . 0 -}}
{{- printf "system:serviceaccount:%s:%s" $root.Release.Namespace (include (index . 1) $root) -}}
{{- end -}}

{{/*
Selector labels of one component. Pass (list . "agent").
*/}}
{{- define "oom-reporter.selectorLabels" -}}
{{- $root := index . 0 -}}
app.kubernetes.io/name: {{ $root.Chart.Name }}
app.kubernetes.io/instance: {{ $root.Release.Name }}
app.kubernetes.io/component: {{ index . 1 }}
{{- end -}}

{{- define "oom-reporter.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
{{- end -}}

{{/*
"true" where floating tags are allowed, the digest is the one this published
chart carries, and the operator set a tag or another repository, whose image that
digest does not name. Pass (dict "root" $ "image" <image values> "path" "image").
*/}}
{{- define "oom-reporter.tagReplacesOwnDigest" -}}
{{- if and .root.Values.allowFloatingImageTags .image.digest -}}
{{- $tagged := .image.tag -}}
{{- $own := printf "%s.digest=%s@%s" .path .image.repository .image.digest -}}
{{- range splitList "\n" (.root.Files.Get "image-digests.txt") -}}
{{- if and (hasPrefix (printf "%s.digest=" $.path) .) (hasSuffix (printf "@%s" $.image.digest) .) (or $tagged (ne . $own)) -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "oom-reporter.image" -}}
{{- $useTag := include "oom-reporter.tagReplacesOwnDigest" (dict "root" $ "image" .Values.image "path" "image") -}}
{{- if and .Values.image.digest (not $useTag) -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else if .Values.allowFloatingImageTags -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default "latest") -}}
{{- else -}}
{{- fail "image must be pinned by digest: set image.digest=sha256:<64 hex digits>. DEV/TEST ONLY: set allowFloatingImageTags=true to allow a floating tag." -}}
{{- end -}}
{{- end -}}

{{/*
What may be done wherever the controller writes.
*/}}
{{- define "oom-reporter.podRules" -}}
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["pods/status"]
  verbs: ["patch"]
- apiGroups: [""]
  resources: ["events"]
  verbs: ["create"]
{{- end -}}
