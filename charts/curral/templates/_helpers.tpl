{{- define "curral.container" -}}
image: {{ printf "%s:%s" .image.repository .image.tag | quote }}
imagePullPolicy: IfNotPresent
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: ["ALL"]
{{- if .resources }}
resources: {{ .resources | mustToJson }}
{{- else }}
resources:
  {{- range $key := list "requests" "limits" }}
  {{ $key }}:
    cpu: {{ $.cpu | quote }}
    memory: {{ $.memory }}
    ephemeral-storage: 1536Mi
  {{- end }}
{{- end }}
{{- end }}

{{- define "curral.pod" -}}
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  fsGroup: 65532
  seccompProfile:
    type: RuntimeDefault
enableServiceLinks: false
automountServiceAccountToken: false
terminationGracePeriodSeconds: 120
{{- end }}

{{- define "curral.operator" -}}
{{ include "curral.container" (dict "image" .values.operatorImage "cpu" "250m" "memory" "96Mi") }}
volumeMounts:
  - {name: inventory, mountPath: /inventory, readOnly: false}
  - {name: api, mountPath: /var/run/secrets/kubernetes.io/serviceaccount, readOnly: true}
env:
  - {name: NAMESPACE, value: {{ .namespace | quote }}}
  - {name: CLUSTER_DOMAIN, value: {{ .values.domain | quote }}}
  - {name: POOLS, value: {{ .pools | quote }}}
  - {name: PREDICTIVE, value: {{ .values.predictive | quote }}}
  - {name: FORECAST_BUDGET, value: {{ .values.forecastBudget | quote }}}
  - {name: HOLD, value: {{ .values.hold | quote }}}
  - {name: ADMIN_REQUESTS, value: "v1"}
{{- end }}

{{- define "curral.pair" -}}
- secret:
    name: {{ index . 0 }}
    items:
      - {key: tls.crt, path: {{ index . 1 }}.pem}
      - {key: tls.key, path: {{ index . 1 }}.key}
{{- end }}

{{- define "curral.certificate" }}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ .name }}
  namespace: {{ .ns | quote }}
spec:
  secretName: {{ .name }}
  issuerRef:
    kind: Issuer
    name: {{ .issuer | quote }}
  dnsNames: [{{ .dns | quote }}]
  usages: ["digital signature", {{ .usage | quote }}]
  privateKey:
    algorithm: ECDSA
    size: 256
    rotationPolicy: Always
{{- end }}


{{/* Resolve the same bounds for inventory, TLS and the shared resource map. */}}
{{- define "curral.workers" -}}
{{- $workers := deepCopy .Values.workers -}}
{{- range $class, $pool := $workers -}}
  {{- $min := int (default $pool.min $pool.autoscaling.min) -}}
  {{- $max := int (default $pool.max $pool.autoscaling.max) -}}
  {{- if not $pool.autoscaling.enabled -}}
    {{- $max = $min -}}
  {{- else if gt $min $max -}}
    {{- fail (printf "workers.%s.min must not exceed max" $class) -}}
  {{- end -}}
  {{- $_ := set $pool "min" $min -}}
  {{- $_ := set $pool "max" $max -}}
{{- end -}}
{{- $workers | mustToJson -}}
{{- end }}
