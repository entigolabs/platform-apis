{{/*
One pool's requirements on the cloud in .Values.cloud. Arguments: root, minSize, maxSize, and az, the
index of the availability zone to pin the pool to, or -1 for none. arm64 gives the pool Arm nodes on
AWS only; the other clouds' test quotas have no Arm capacity.
*/}}
{{- define "test-zones.requirements" -}}
{{- $cloud := .root.Values.cloud }}
{{- if eq $cloud "azure" }}
- key: instance-type
  values:
    - Standard_D2s_v6
{{- if ge (int .az) 0 }}
- key: zone
  values:
    - {{ index (list "1" "2" "3") (int .az) | quote }}
{{- end }}
{{- else if eq $cloud "oracle" }}
- key: instance-type
  values:
    - VM.Standard.E4.Flex
- key: oci/ocpus
  value: 1
- key: oci/memory-gb
  value: 8
{{- else }}
- key: instance-type
  values:
    - {{ ternary "t4g.large" "t3.large" (default false .arm64) }}
{{- if hasKey . "amiType" }}
- key: ami-type
  value: {{ .amiType }}
{{- end }}
{{- if ge (int .az) 0 }}
- key: zone
  values:
    - {{ index (list "eu-north-1a" "eu-north-1b" "eu-north-1c") (int .az) }}
{{- end }}
{{- end }}
- key: capacity-type
  value: ON_DEMAND
- key: min-size
  value: {{ .minSize }}
- key: max-size
  value: {{ .maxSize }}
{{- end }}
