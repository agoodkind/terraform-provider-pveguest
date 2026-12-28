package provider

import (
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	regularFileTypes = []string{"regular file", "regular empty file"}

	httpsURLPattern = regexp.MustCompile(`^https://[^\s\x00]+$`)
)

type downloadResource struct {
	data *providerData
}

type downloadModel struct {
	Node                    types.String `tfsdk:"node"`
	VMID                    types.Int64  `tfsdk:"vmid"`
	Kind                    types.String `tfsdk:"kind"`
	URL                     types.String `tfsdk:"url"`
	SHA256                  types.String `tfsdk:"sha256"`
	Fetch                   types.String `tfsdk:"fetch"`
	ArchiveMember           types.String `tfsdk:"archive_member"`
	RequestHeadersWO        types.Map    `tfsdk:"request_headers_wo"`
	RequestHeadersWOVersion types.Int64  `tfsdk:"request_headers_wo_version"`
	Path                    types.String `tfsdk:"path"`
	Mode                    types.String `tfsdk:"mode"`
	Owner                   types.String `tfsdk:"owner"`
	Group                   types.String `tfsdk:"group"`
	FileSHA256              types.String `tfsdk:"file_sha256"`
	WriteID                 types.String `tfsdk:"write_id"`
}
