/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: Apache-2.0
*/

package template

const DefaultCrypto = `---
{{ with $w := . -}}
OrdererOrgs:{{ range $org := .OrdererOrgs }}
- Name: {{ .Name }}
  Domain: {{ .Domain }}
  EnableNodeOUs: {{ .EnableNodeOUs }}
  {{- if or .CA .PublicKeyAlgorithm }}
  CA:{{ if and .CA .CA.Hostname }}
    Hostname: {{ .CA.Hostname }}
  {{- end }}
  {{- if .PublicKeyAlgorithm }}
    PublicKeyAlgorithm: {{ .PublicKeyAlgorithm }}
  {{- end }}
  {{- end }}
  {{- if .PublicKeyAlgorithm }}
  Users:
    PublicKeyAlgorithm: {{ .PublicKeyAlgorithm }}
  {{- end }}
  Specs:{{ range $w.OrderersInOrg .Name }}
  - Hostname: {{ .Name }}
    {{- if $org.PublicKeyAlgorithm }}
    PublicKeyAlgorithm: {{ $org.PublicKeyAlgorithm }}
    {{- end }}
    SANS:
    - localhost
    - 127.0.0.1
    - ::1
  {{- end }}
{{- end }}

PeerOrgs:{{ range $org := .PeerOrgs }}
- Name: {{ .Name }}
  Domain: {{ .Domain }}
  EnableNodeOUs: {{ .EnableNodeOUs }}
  {{- if or .CA .PublicKeyAlgorithm }}
  CA:{{ if and .CA .CA.Hostname }}
    hostname: {{ .CA.Hostname }}
    SANS:
    - localhost
    - 127.0.0.1
    - ::1
  {{- end }}
  {{- if .PublicKeyAlgorithm }}
    PublicKeyAlgorithm: {{ .PublicKeyAlgorithm }}
  {{- end }}
  {{- end }}
  Users:
    Count: {{ .Users }}
    {{- if .PublicKeyAlgorithm }}
    PublicKeyAlgorithm: {{ .PublicKeyAlgorithm }}
    {{- end }}
  Specs:{{ range $w.PeersInOrg .Name }}
  - Hostname: {{ .Name }}
    {{- if $org.PublicKeyAlgorithm }}
    PublicKeyAlgorithm: {{ $org.PublicKeyAlgorithm }}
    {{- end }}
    SANS:
    - localhost
    - 127.0.0.1
    - ::1
  {{- end }}
{{- end }}
{{- end }}
`

const OrgUpdateCryptoTemplate = `---
{{ with $w := . -}}
PeerOrgs:{{ range .PeerOrgs }}
- Name: {{ .Name }}
  Domain: {{ .Domain }}
  EnableNodeOUs: {{ .EnableNodeOUs }}
  {{- if .CA }}
  CA:{{ if .CA.Hostname }}
    hostname: {{ .CA.Hostname }}
    SANS:
    - localhost
    - 127.0.0.1
    - ::1
  {{- end }}
  {{- end }}
  Users:
    Count: {{ .Users }}
  Specs:{{ range $w.PeersInOrg .Name }}
  - Hostname: {{ .Name }}
    SANS:
    - localhost
    - 127.0.0.1
    - ::1
  {{- end }}
{{- end }}
{{ end }}
`
