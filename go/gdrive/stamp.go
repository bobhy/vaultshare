package gdrive

import (
	"errors"
	"fmt"

	"vaultshare/go/syncstate"
)

// Drive appProperties keys that carry stamps (dev-docs/drive-api-design.md §5).
// appProperties are private to this app's OAuth client, so other apps neither
// see nor change them.
const (
	// AppPropWriter is the clientId of the client that wrote the content.
	AppPropWriter = "vsw"
	// AppPropWriteBase is the headRevisionId the written content started from.
	AppPropWriteBase = "vsb"
	// AppPropTrasher is the clientId of the client that trashed the file.
	AppPropTrasher = "vst"
	// AppPropTrashBase is the headRevisionId the trashing client had seen.
	AppPropTrashBase = "vstb"

	// maxAppPropertyBytes is Drive's limit on one appProperties key plus value, in
	// UTF-8 bytes.
	maxAppPropertyBytes = 124
)

// ErrInvalidStamp is returned, before any request is sent, for a stamp Drive
// would reject or the engine could not read back: no client, or a value too long
// for appProperties.
var ErrInvalidStamp = errors.New("gdrive: invalid stamp")

// parseStamps reads the write and trash stamps out of a file's appProperties. A
// stamp is present only when its client key is set; unknown keys are ignored.
func parseStamps(props map[string]string) (write, trash *syncstate.Stamp) {
	if c := props[AppPropWriter]; c != "" {
		write = &syncstate.Stamp{Client: c, Base: props[AppPropWriteBase]}
	}
	if c := props[AppPropTrasher]; c != "" {
		trash = &syncstate.Stamp{Client: c, Base: props[AppPropTrashBase]}
	}
	return write, trash
}

// writeStampProps returns the appProperties a content write sends: the write
// stamp, with the trash stamp cleared (a written file is no longer trashed).
func writeStampProps(stamp syncstate.Stamp) (map[string]any, error) {
	if err := validateStamp(stamp, AppPropWriter, AppPropWriteBase); err != nil {
		return nil, err
	}
	props := clearTrashStampProps()
	props[AppPropWriter] = stamp.Client
	props[AppPropWriteBase] = valueOrNull(stamp.Base)
	return props, nil
}

// trashStampProps returns the appProperties a trash sends: the trash stamp only,
// leaving the write stamp of the trashed content in place.
func trashStampProps(stamp syncstate.Stamp) (map[string]any, error) {
	if err := validateStamp(stamp, AppPropTrasher, AppPropTrashBase); err != nil {
		return nil, err
	}
	return map[string]any{
		AppPropTrasher:   stamp.Client,
		AppPropTrashBase: valueOrNull(stamp.Base),
	}, nil
}

// clearTrashStampProps returns appProperties that remove the trash stamp (Drive
// deletes a property sent as null).
func clearTrashStampProps() map[string]any {
	return map[string]any{AppPropTrasher: nil, AppPropTrashBase: nil}
}

// valueOrNull sends an empty value as null, which removes the property instead
// of storing an empty string.
func valueOrNull(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func validateStamp(stamp syncstate.Stamp, clientKey, baseKey string) error {
	if stamp.Client == "" {
		return fmt.Errorf("%w: no client", ErrInvalidStamp)
	}
	for key, value := range map[string]string{clientKey: stamp.Client, baseKey: stamp.Base} {
		if len(key)+len(value) > maxAppPropertyBytes {
			return fmt.Errorf("%w: %s is %d bytes; key plus value must fit in %d", ErrInvalidStamp, key, len(value), maxAppPropertyBytes)
		}
	}
	return nil
}
