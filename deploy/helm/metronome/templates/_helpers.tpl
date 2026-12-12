{{- define "metronome.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "metronome.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := include "metronome.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "metronome.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "metronome.selectorLabels" -}}
app.kubernetes.io/name: {{ include "metronome.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "metronome.labels" -}}
helm.sh/chart: {{ include "metronome.chart" . }}
{{ include "metronome.selectorLabels" . }}
{{- if and .Values.image.tag (not .Values.image.digest) }}
app.kubernetes.io/version: {{ .Values.image.tag | toString | trunc 63 | trimSuffix "-" | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "metronome.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "metronome.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "metronome.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (toString .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{- define "metronome.secretEnv" -}}
{{- range . }}
- name: {{ .name | quote }}
  valueFrom:
    secretKeyRef:
      name: {{ .secretName | quote }}
      key: {{ .key | quote }}
{{- end -}}
{{- end -}}

{{- /* Parse a positive Go duration into nanoseconds without overflowing int64.
     Split integer/fractional parts so a fractional second is not lost beside a large integer. */ -}}
{{- define "metronome.standbyHoldNanos" -}}
{{- $error := "standby.hold must be a Go duration string of at least 1s within the duration range (for example 25s or 1m30s)" -}}
{{- if not (kindIs "string" .) -}}
{{- fail $error -}}
{{- end -}}
{{- $part := `([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)` -}}
{{- if not (regexMatch (printf `^\+?(%s)+$` $part) .) -}}
{{- fail $error -}}
{{- end -}}
{{- $units := dict "ns" 1 "us" 1000 "µs" 1000 "μs" 1000 "ms" 1000000 "s" 1000000000 "m" 60000000000 "h" 3600000000000 -}}
{{- $limit := int64 "9223372036854775807" -}}
{{- $total := int64 0 -}}
{{- range regexFindAll $part . -1 -}}
{{- $unit := int64 (get $units (regexFind `(ns|us|µs|μs|ms|s|m|h)$` .)) -}}
{{- $number := regexFind `^[0-9.]+` . -}}
{{- $pieces := splitList "." $number -}}
{{- $whole := regexReplaceAll `^0+` (index $pieces 0) "" -}}
{{- $maxWhole := printf "%d" (div $limit $unit) -}}
{{- if or (gt (len $whole) (len $maxWhole)) (and (eq (len $whole) (len $maxWhole)) (gt $whole $maxWhole)) -}}
{{- fail $error -}}
{{- end -}}
{{- $nanos := mul (int64 $whole) $unit -}}
{{- if eq (len $pieces) 2 -}}
{{- /* Like time.ParseDuration, truncate each fractional component to nanoseconds. */ -}}
{{- $fraction := int64 (mulf (float64 (printf "0.%s" (index $pieces 1))) (float64 $unit) | floor) -}}
{{- if gt $fraction (sub $limit $nanos) -}}
{{- fail $error -}}
{{- end -}}
{{- $nanos = add $nanos $fraction -}}
{{- end -}}
{{- if gt $nanos (sub $limit $total) -}}
{{- fail $error -}}
{{- end -}}
{{- $total = add $total $nanos -}}
{{- end -}}
{{- if lt $total 1000000000 -}}
{{- fail $error -}}
{{- end -}}
{{- $total -}}
{{- end -}}

{{- define "metronome.validate" -}}
{{- if not (or .Values.image.tag .Values.image.digest) -}}
{{- fail "set image.tag to a published Metronome version (or image.digest); the chart does not default to a rolling tag" -}}
{{- end -}}
{{- if not .Values.actor -}}
{{- fail "actor must be nonempty (METRONOME_ACTOR)" -}}
{{- end -}}
{{- if not (has .Values.database.type (list "postgres" "sqlite")) -}}
{{- fail "database.type must be postgres or sqlite" -}}
{{- end -}}
{{- $replicas := .Values.standby.replicas -}}
{{- if or (not (has (kindOf $replicas) (list "int" "int64" "float64"))) (ne (float64 $replicas) (floor (float64 $replicas))) (lt (float64 $replicas) 1.0) -}}
{{- fail "standby.replicas must be an integer of at least 1" -}}
{{- end -}}
{{- if gt (float64 $replicas) 1.0 -}}
{{- if not .Values.standby.enabled -}}
{{- fail "standby.replicas above 1 requires standby.enabled=true: only one replica can hold the writer lock, and the others must wait as standbys" -}}
{{- end -}}
{{- end -}}
{{- if and (gt (float64 $replicas) 1.0) (get (.Values.config.auth | default dict) "board_origin") -}}
{{- if not (kindIs "slice" .Values.standby.podNetworks) -}}
{{- fail "standby.podNetworks must be set to a list of the cluster's pod CIDRs (or [] to trust none) when standby.replicas is above 1 and config.auth.board_origin is set: the writer trusts X-Forwarded-For from these networks, so the chart has no default" -}}
{{- end -}}
{{- end -}}
{{- if and .Values.standby.advertiseAllowGlobalCIDRs (not .Values.standby.advertiseAllowGlobal) -}}
{{- fail "standby.advertiseAllowGlobalCIDRs requires standby.advertiseAllowGlobal=true" -}}
{{- end -}}
{{- if and .Values.standby.advertiseAllowGlobal (not .Values.standby.advertiseAllowGlobalCIDRs) -}}
{{- fail "standby.advertiseAllowGlobal=true requires a non-empty standby.advertiseAllowGlobalCIDRs: without it any global-unicast address a writer publishes is accepted and a standby forwards credentials to it" -}}
{{- end -}}
{{- if and .Values.standby.podDisruptionBudget.enabled (le (float64 $replicas) 1.0) -}}
{{- fail "standby.podDisruptionBudget.enabled requires standby.replicas of at least 2: with one replica minAvailable 1 would block every node drain" -}}
{{- end -}}
{{- if .Values.standby.enabled -}}
{{- if ne .Values.database.type "postgres" -}}
{{- fail "standby.enabled requires database.type=postgres" -}}
{{- end -}}
{{- if .Values.authProxy.enabled -}}
{{- fail "standby.enabled does not support authProxy.enabled: proxy shutdown is not drained" -}}
{{- end -}}
{{- range $setting := list (dict "name" "terminationGracePeriodSeconds" "value" .Values.terminationGracePeriodSeconds "minimum" 20) (dict "name" "standby.minReadySeconds" "value" .Values.standby.minReadySeconds "minimum" 1) -}}
{{- /* Values files and --set use different numeric kinds. Check before conversion. */ -}}
{{- $numeric := has (kindOf $setting.value) (list "int" "int64" "float64") -}}
{{- if not $numeric -}}
{{- fail (printf "%s must be an integer at least %d when standby.enabled=true" $setting.name $setting.minimum) -}}
{{- end -}}
{{- $number := float64 $setting.value -}}
{{- if or (ne $number (floor $number)) (lt $number (float64 $setting.minimum)) -}}
{{- fail (printf "%s must be an integer at least %d when standby.enabled=true" $setting.name $setting.minimum) -}}
{{- end -}}
{{- end -}}
{{- $hold := include "metronome.standbyHoldNanos" .Values.standby.hold | int64 -}}
{{- /* Compare seconds without multiplying arbitrary minReadySeconds into int64 overflow. */ -}}
{{- $budget := addf (float64 .Values.standby.minReadySeconds) 18 -}}
{{- $seconds := div $hold 1000000000 | float64 -}}
{{- if or (gt $budget $seconds) (and (eq $budget $seconds) (eq (mod $hold 1000000000) 0)) -}}
{{- fail "standby.hold must exceed standby.minReadySeconds plus 18s (3s drain + 15s release allowance); raise standby.hold with standby.minReadySeconds and allow extra startup time" -}}
{{- end -}}
{{- end -}}
{{- if and (eq .Values.database.type "postgres") (not .Values.database.postgres.existingSecret) -}}
{{- fail (printf "database.postgres.existingSecret is required when database.type is postgres: create a Secret holding the postgres:// URL under key %s, or set database.type=sqlite" .Values.database.postgres.key) -}}
{{- end -}}
{{- if and .Values.database.postgres.asFile (ne .Values.database.type "postgres") -}}
{{- fail "database.postgres.asFile requires database.type=postgres" -}}
{{- end -}}
{{- if and .Values.secretFiles (eq .Values.database.type "postgres") (not .Values.database.postgres.asFile) -}}
{{- fail "secretFiles with PostgreSQL requires database.postgres.asFile=true" -}}
{{- end -}}
{{- $files := (include "metronome.secretFiles" . | fromYaml).files -}}
{{- if $files -}}
{{- if or .Values.secretEnv .Values.envFromSecrets -}}
{{- fail "secretEnv and envFromSecrets are not allowed in secret file mode" -}}
{{- end -}}
{{- $known := list "GH_TOKEN" "GITHUB_TOKEN" "GH_ENTERPRISE_TOKEN" "GITHUB_ENTERPRISE_TOKEN" "METRONOME_DB" "METRONOME_GITHUB_APP_PRIVATE_KEY" "METRONOME_BOARD_SESSION_KEY" -}}
{{- $connectorNames := dict -}}
{{- range .Values.config.connectors -}}
  {{- range .token_envs -}}
    {{- $_ := set $connectorNames . true -}}
  {{- end -}}
  {{- with .token_env -}}
    {{- $_ := set $connectorNames . true -}}
  {{- end -}}
{{- end -}}
{{- range .Values.secretFiles -}}
  {{- $name := .name | default "" | toString -}}
  {{- if eq $name "METRONOME_DB" -}}
    {{- fail "METRONOME_DB is managed by database.postgres.asFile, not secretFiles" -}}
  {{- end -}}
  {{- $reserved := or (has $name (list "PATH" "HOME" "USER" "LOGNAME" "SHELL" "PWD" "OLDPWD" "TMPDIR" "TERM" "LANG" "LANGUAGE" "TZ" "TMP" "TEMP" "ENV" "BASH_ENV" "CDPATH" "SHELLOPTS" "BASHOPTS" "SSL_CERT_FILE" "SSL_CERT_DIR" "CURL_CA_BUNDLE")) (hasSuffix "_PROXY" $name) (regexMatch `^(METRONOME_|LC_|XDG_|GIT_|GH_|GITHUB_|SSL_CERT_|GO|LD_|DYLD_|SSH_)` $name) -}}
  {{- if or (not (regexMatch `^[A-Z_][A-Z0-9_]*$` $name)) (hasSuffix "_FILE" $name) (and $reserved (not (has $name $known))) -}}
    {{- fail (printf "invalid secretFiles name %q" $name) -}}
  {{- end -}}
{{- end -}}
{{- $declared := dict -}}
{{- range $files -}}
  {{- $path := printf "%s_FILE" .name -}}
  {{- if hasKey $declared .name -}}
    {{- fail (printf "duplicate secretFiles name %s" .name) -}}
  {{- end -}}
  {{- if not (and .secretName .key) -}}
    {{- fail (printf "secret file for %s requires a nonempty secretName and key" .name) -}}
  {{- end -}}
  {{- if hasKey $connectorNames $path -}}
    {{- fail (printf "%s cannot also be a connector credential" $path) -}}
  {{- end -}}
  {{- $_ := set $declared .name true -}}
  {{- $_ := set $declared $path true -}}
{{- end -}}
{{- range .Values.extraEnv -}}
  {{- $name := .name | default "" | toString -}}
  {{- if or (hasKey (.valueFrom | default dict) "secretKeyRef") (has $name $known) (eq $name "METRONOME_DB_FILE") (hasKey $declared $name) (hasKey $connectorNames $name) (and (ne $name "METRONOME_GITHUB_APP_PRIVATE_KEY_FILE") (regexMatch `(?i)(TOKEN|SECRET|PASSWORD|PASSWD|PRIVATE_KEY|API_KEY|CREDENTIAL|(^|_)PAT$)` $name)) -}}
    {{- fail (printf "extraEnv name %q is not allowed in secret file mode" $name) -}}
  {{- end -}}
{{- end -}}
{{- end -}}
{{- if and .Values.authProxy.enabled (not (and .Values.authProxy.image.repository .Values.authProxy.image.tag)) -}}
{{- fail "authProxy.enabled requires authProxy.image.repository and authProxy.image.tag" -}}
{{- end -}}

{{- if and .Values.ingress.enabled (not .Values.authProxy.enabled) (not .Values.ingress.allowWithoutProxy) -}}
{{- fail "the board and API are unauthenticated: enable authProxy, or set ingress.allowWithoutProxy=true if the ingress controller authenticates" -}}
{{- end -}}
{{- $files := .Values.branding.files -}}
{{- $hasFiles := or $files.logo $files.logoDark $files.favicon $files.theme -}}
{{- range $field, $key := $files -}}
{{- if not (has $field (list "logo" "logoDark" "favicon" "theme")) -}}
{{- fail (printf "unknown branding.files key %s" $field) -}}
{{- end -}}
{{- if and $key (or (not (regexMatch `^[A-Za-z0-9._-]+$` (toString $key))) (hasPrefix ".." (toString $key)) (eq (toString $key) ".")) -}}
{{- fail (printf "branding.files.%s must be a ConfigMap file key" $field) -}}
{{- end -}}
{{- end -}}
{{- if .Values.branding.existingConfigMap -}}
{{- if not $hasFiles -}}
{{- fail "branding.existingConfigMap requires at least one branding.files key" -}}
{{- end -}}
{{- $brand := .Values.config.branding | default dict -}}
{{- if or $brand.logo $brand.logo_dark $brand.favicon $brand.theme -}}
{{- fail "set branding files under branding.files, not config.branding, when using branding.existingConfigMap" -}}
{{- end -}}
{{- else if $hasFiles -}}
{{- fail "branding.files requires branding.existingConfigMap" -}}
{{- end -}}
{{- end -}}

{{- define "metronome.secretFiles" -}}
{{- $files := .Values.secretFiles | default list -}}
{{- if and (eq .Values.database.type "postgres") .Values.database.postgres.asFile -}}
  {{- $files = append $files (dict "name" "METRONOME_DB" "secretName" .Values.database.postgres.existingSecret "key" .Values.database.postgres.key) -}}
{{- end -}}
{{- toYaml (dict "files" $files) -}}
{{- end -}}
