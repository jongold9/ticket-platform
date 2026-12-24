{{/* Settings that would only fail during a sale are refused here. */}}
{{- define "checks" -}}
{{- $a := .Values.autoscaling -}}
{{- $connections := mul (add $a.maxReplicas 1) .Values.shop.databaseConnections -}}
{{- if gt (add $connections 10) (int .Values.postgres.maxConnections) -}}
{{- fail (printf "%d replicas and one more during a rollout need %d database connections, and 10 are kept for administration, but postgres.maxConnections is %v" (int $a.maxReplicas) $connections .Values.postgres.maxConnections) -}}
{{- end -}}
{{/* A buyer who is let in sends about 3 requests: hold, pay and one repeat. The minimum must be able to serve them. */}}
{{- if gt (mul 3 .Values.shop.admitPerSecond) (mul $a.minReplicas $a.requestsPerSecondPerReplica) -}}
{{- fail (printf "shop.admitPerSecond %v is more than %v replicas can serve" .Values.shop.admitPerSecond $a.minReplicas) -}}
{{- end -}}
{{- end -}}
