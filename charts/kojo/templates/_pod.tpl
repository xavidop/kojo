{{/*
Annotations that roll a pod when what it reads changes. The kōjō and the
kojo-proxy pods both read kojo.yaml and the same secrets.
*/}}
{{- define "kojo.checksumAnnotations" -}}
{{- if not .Values.existingConfigMap }}
checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
{{- end }}
{{- if or .Values.secrets.create .Values.database.externalUrl }}
checksum/secrets: {{ include (print $.Template.BasePath "/secret.yaml") . | sha256sum }}
{{- end }}
{{- end }}

{{/*
The kōjō pod template (`kojo serve`).
*/}}
{{- define "kojo.podTemplate" -}}
metadata:
  {{- $annotations := include "kojo.checksumAnnotations" . }}
  {{- if or $annotations .Values.podAnnotations }}
  annotations:
    {{- with $annotations }}
    {{- . | nindent 4 }}
    {{- end }}
    {{- with .Values.podAnnotations }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  {{- end }}
  labels:
    {{- include "kojo.labels" . | nindent 4 }}
    app.kubernetes.io/component: server
    {{- with .Values.podLabels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
spec:
  serviceAccountName: {{ include "kojo.serviceAccountName" . }}
  automountServiceAccountToken: {{ .Values.serviceAccount.automount }}
  # Service links would add KOJO_*_PORT variables for this release's Services,
  # next to the KOJO_* variables the chart sets.
  enableServiceLinks: false
  {{- with .Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.priorityClassName }}
  priorityClassName: {{ . }}
  {{- end }}
  terminationGracePeriodSeconds: {{ int .Values.terminationGracePeriodSeconds }}
  {{- with .Values.podSecurityContext }}
  securityContext:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- if .Values.postgresql.enabled }}
  initContainers:
    # `kojo serve` runs the migrations when it starts and exits when Postgres
    # does not answer. Waiting here keeps a first install from crash-looping
    # while the bundled Postgres initializes.
    - name: wait-for-postgresql
      image: {{ include "kojo.postgresqlImage" . | quote }}
      imagePullPolicy: {{ .Values.postgresql.image.pullPolicy }}
      command:
        - sh
        - -c
        - |
          until pg_isready -q -h "$PGHOST" -p 5432 -U "$PGUSER" -d "$PGDATABASE"; do
            echo "waiting for $PGHOST:5432"
            sleep 2
          done
      env:
        - name: PGHOST
          value: {{ include "kojo.postgresqlName" . | quote }}
        - name: PGUSER
          value: {{ .Values.postgresql.auth.username | quote }}
        - name: PGDATABASE
          value: {{ .Values.postgresql.auth.database | quote }}
      resources:
        requests:
          cpu: 10m
          memory: 16Mi
        limits:
          memory: 64Mi
      securityContext:
        readOnlyRootFilesystem: true
        runAsNonRoot: true
        allowPrivilegeEscalation: false
        capabilities:
          drop:
            - ALL
  {{- end }}
  containers:
    - name: kojo
      image: {{ include "kojo.image" . | quote }}
      imagePullPolicy: {{ .Values.image.pullPolicy }}
      args:
        - serve
        - -f
        - /etc/kojo/kojo.yaml
        {{- range .Values.extraArgs }}
        - {{ . | quote }}
        {{- end }}
      ports:
        - name: http
          containerPort: 8080
          protocol: TCP
        - name: metrics
          containerPort: 9090
          protocol: TCP
      env:
        {{- include "kojo.env" . | nindent 8 }}
        {{- with .Values.extraEnv }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      {{- with (include "kojo.envFrom" . | trim) }}
      envFrom:
        {{- . | nindent 8 }}
      {{- end }}
      {{- with .Values.startupProbe }}
      startupProbe:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.livenessProbe }}
      livenessProbe:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.readinessProbe }}
      readinessProbe:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.lifecycle }}
      lifecycle:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.resources }}
      resources:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.securityContext }}
      securityContext:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      volumeMounts:
        - name: config
          mountPath: /etc/kojo
          readOnly: true
        - name: tmp
          mountPath: /tmp
        - name: data
          mountPath: /var/lib/kojo
        {{- with .Values.extraVolumeMounts }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
  volumes:
    - name: config
      configMap:
        name: {{ include "kojo.configMapName" . }}
        items:
          - key: kojo.yaml
            path: kojo.yaml
    - name: tmp
      emptyDir: {}
    - name: data
      emptyDir: {}
    {{- with .Values.extraVolumes }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  {{- with .Values.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with (include "kojo.affinity" . | trim) }}
  affinity:
    {{- . | nindent 4 }}
  {{- end }}
  {{- with .Values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.topologySpreadConstraints }}
  topologySpreadConstraints:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end }}
