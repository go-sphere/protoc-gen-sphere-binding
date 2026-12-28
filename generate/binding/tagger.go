// Package binding implements protoc-gen-sphere-binding. It derives Sphere
// binding metadata from protobuf descriptors and applies the resulting struct
// tags to protoc-gen-go output.
package binding

import (
	"fmt"
	"maps"
	"strings"

	"github.com/fatih/structtag"
	"github.com/go-sphere/binding/sphere/binding"
	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var noJSONBinding = map[binding.BindingLocation]string{
	binding.BindingLocation_BINDING_LOCATION_QUERY:  "query",
	binding.BindingLocation_BINDING_LOCATION_URI:    "uri",
	binding.BindingLocation_BINDING_LOCATION_FORM:   "form",
	binding.BindingLocation_BINDING_LOCATION_HEADER: "header",
}

// extractFile walks every top-level message in file and collects the struct
// tags that should be applied to the generated Go structs. It is pure: it only
// reads the descriptor and never touches the filesystem.
func extractFile(file *protogen.File, config *Config) (StructTags, error) {
	tags := make(StructTags)
	for _, message := range file.Messages {
		extraTags, err := extractMessage(message, binding.BindingLocation_BINDING_LOCATION_UNSPECIFIED, nil, config)
		if err != nil {
			return nil, err
		}
		for name, tag := range extraTags {
			if len(tag) > 0 {
				tags[name] = tag
			}
		}
	}
	return tags, nil
}

func resolveLocationAndAutoTags(
	options proto.Message,
	locationExt protoreflect.ExtensionType,
	autoTagsExt protoreflect.ExtensionType,
	defaultLocation binding.BindingLocation,
	defaultAutoTags []string,
) (binding.BindingLocation, []string) {
	location := defaultLocation
	if proto.HasExtension(options, locationExt) {
		location = proto.GetExtension(options, locationExt).(binding.BindingLocation)
	}

	autoTags := defaultAutoTags
	if proto.HasExtension(options, autoTagsExt) {
		autoTags = proto.GetExtension(options, autoTagsExt).([]string)
	}

	return location, autoTags
}

func setTag(tags *structtag.Tags, key, name string) error {
	if key == "" {
		return nil
	}
	if err := ValidateTagKey(key); err != nil {
		return err
	}
	return tags.Set(&structtag.Tag{
		Key:     key,
		Name:    name,
		Options: nil,
	})
}

func setTagsByKeys(tags *structtag.Tags, keys []string, name string) error {
	for _, key := range keys {
		if err := setTag(tags, key, name); err != nil {
			return err
		}
	}
	return nil
}

func extractMessage(message *protogen.Message, location binding.BindingLocation, autoTags []string, config *Config) (StructTags, error) {
	tags := make(StructTags)

	location, autoTags = resolveLocationAndAutoTags(
		message.Desc.Options(),
		binding.E_DefaultLocation,
		binding.E_DefaultAutoTags,
		location,
		autoTags,
	)

	messageTags := make(map[string]*structtag.Tags)

	// process fields (skip real oneof members; they are tagged on wrappers below)
	for _, field := range message.Fields {
		if field.Oneof != nil && !field.Oneof.Desc.IsSynthetic() {
			continue
		}
		fieldTags, err := extractField(field, location, autoTags, config)
		if err != nil {
			return nil, err
		}
		if fieldTags.Len() > 0 {
			messageTags[field.GoName] = fieldTags
		}
	}

	// process one_of (skip proto3 optional synthetic oneofs; those fields
	// were already tagged in the parent loop above)
	for _, oneOf := range message.Oneofs {
		if oneOf.Desc.IsSynthetic() {
			continue
		}
		// A oneof does not inherit the message's default_location: its members
		// bind through the JSON body unless default_oneof_location or a member's
		// own location says otherwise. protoc-gen-sphere only binds real oneof
		// members from the body, so inheriting QUERY/URI/HEADER here would emit
		// tags the runtime never reads, or reject message-typed members outright.
		// Auto tags are still inherited.
		oneOfLocation, oneOfAutoTags := resolveLocationAndAutoTags(
			oneOf.Desc.Options(),
			binding.E_DefaultOneofLocation,
			binding.E_DefaultOneofAutoTags,
			binding.BindingLocation_BINDING_LOCATION_UNSPECIFIED,
			autoTags,
		)

		for _, field := range oneOf.Fields {
			fieldTags, err := extractField(field, oneOfLocation, oneOfAutoTags, config)
			if err != nil {
				return nil, err
			}
			if fieldTags.Len() == 0 {
				continue
			}
			// protoc-gen-go emits every oneof member in its own wrapper struct
			// with a single field `{Field}`, so the tag is keyed by that wrapper.
			// field.GoIdent is the wrapper's name, including the "_" suffix
			// protoc-gen-go adds when `{Message}_{Field}` collides with a
			// nested type.
			tags[field.GoIdent.GoName] = map[string]*structtag.Tags{field.GoName: fieldTags}
		}
	}

	// Nested type definitions do not inherit QUERY/URI/HEADER from the
	// enclosing message: a JSON body field of a nested type would otherwise
	// get json:"-" plus query tags. Map entries are skipped entirely.
	for _, nested := range message.Messages {
		if nested.Desc.IsMapEntry() {
			continue
		}
		extraTags, err := extractMessage(nested, binding.BindingLocation_BINDING_LOCATION_UNSPECIFIED, nil, config)
		if err != nil {
			return nil, err
		}
		maps.Copy(tags, extraTags)
	}

	tags[message.GoIdent.GoName] = messageTags
	return tags, nil
}

// checkBindable returns an error when the runtime binder cannot read field from
// location, so that no struct tag is written that it cannot satisfy. FORM takes
// bytes as well as what isScalarBindable accepts: a form value can be any text.
//
// Mirrors protoc-gen-sphere's parser.checkScalarBindable and checkFormBindable.
// The shared fixture testdata/proto/scalar_bindability.proto and its expected
// table testdata/golden/scalar_bindability.golden pin the decisions in both repos
// (TestScalarBindabilityContract). Keep them byte-identical; update both.
func checkBindable(field *protogen.Field, location binding.BindingLocation, tag string) error {
	if isScalarBindable(field) {
		return nil
	}
	supported := "scalar and enum types"
	if location == binding.BindingLocation_BINDING_LOCATION_FORM {
		if field.Desc.Kind() == protoreflect.BytesKind {
			return nil
		}
		supported = "scalar, enum and bytes types, and singular messages,"
	}
	return fmt.Errorf("field `%s` of type `%s` cannot be bound to %q: only %s are supported there",
		field.Desc.FullName(),
		fieldKindDesc(field),
		tag,
		supported,
	)
}

// needsFieldBinder reports whether a field_binder of protoc-gen-sphere reads the
// field instead of BindForm. Such a field gets no form tag: the form decoder
// rejects a struct with a tagged field of a type it cannot read. A message
// without a field_binder is an error in protoc-gen-sphere.
func needsFieldBinder(field *protogen.Field, location binding.BindingLocation) bool {
	return location == binding.BindingLocation_BINDING_LOCATION_FORM &&
		field.Message != nil && field.Desc.Cardinality() != protoreflect.Repeated
}

// isScalarBindable reports whether field can be bound from a single string token
// (query/uri/header). Maps, bytes and messages cannot: the form decoders the
// httpx adapters use have no conversion for well-known types such as
// Timestamp, Duration or wrapperspb.*Value either.
func isScalarBindable(field *protogen.Field) bool {
	if field.Desc.IsMap() {
		return false
	}
	switch field.Desc.Kind() {
	case protoreflect.BytesKind, protoreflect.MessageKind, protoreflect.GroupKind:
		return false
	default:
		return true
	}
}

// fieldKindDesc returns a human-readable description of a field's type for use
// in error messages (e.g. "map", "bytes", "message").
func fieldKindDesc(field *protogen.Field) string {
	switch {
	case field.Desc.IsMap():
		return "map"
	case field.Desc.Kind() == protoreflect.BytesKind:
		return "bytes"
	case field.Desc.Kind() == protoreflect.MessageKind || field.Desc.Kind() == protoreflect.GroupKind:
		return "message"
	default:
		return field.Desc.Kind().String()
	}
}

// headerName returns the header a field binds to by default. HTTP header names
// use hyphens, and nginx drops a request header with an underscore by default.
//
// Mirrored by hand in protoc-gen-sphere's parser.headerName, which puts the name
// in the Swagger docs.
func headerName(fieldName string) string {
	return strings.ReplaceAll(fieldName, "_", "-")
}

func extractField(field *protogen.Field, location binding.BindingLocation, autoTags []string, config *Config) (*structtag.Tags, error) {
	location, autoTags = resolveLocationAndAutoTags(
		field.Desc.Options(),
		binding.E_Location,
		binding.E_AutoTags,
		location,
		autoTags,
	)

	fieldTags := &structtag.Tags{}
	fieldName := string(field.Desc.Name())

	// Add auto tags
	if err := setTagsByKeys(fieldTags, autoTags, fieldName); err != nil {
		return nil, err
	}

	// Add sphere binding tags
	if tag, ok := noJSONBinding[location]; ok {
		if !needsFieldBinder(field, location) {
			if err := checkBindable(field, location, tag); err != nil {
				return nil, err
			}
			name := fieldName
			if location == binding.BindingLocation_BINDING_LOCATION_HEADER {
				name = headerName(fieldName)
			}
			if err := setTag(fieldTags, tag, name); err != nil {
				return nil, err
			}
			if err := setTagsByKeys(fieldTags, config.BindingAliases[tag], name); err != nil {
				return nil, err
			}
		}
		if config.AutoRemoveJSON {
			if err := setTag(fieldTags, "json", "-"); err != nil {
				return nil, err
			}
		}
	}

	// Manual tags override all previous settings
	if proto.HasExtension(field.Desc.Options(), binding.E_Tags) {
		tags := proto.GetExtension(field.Desc.Options(), binding.E_Tags).([]string)
		for _, tag := range tags {
			if len(tag) == 0 {
				continue
			}
			parse, err := structtag.Parse(tag)
			if err != nil {
				return nil, err
			}
			if parse == nil {
				continue
			}
			for _, t := range parse.Tags() {
				if err := ValidateTagKey(t.Key); err != nil {
					return nil, fmt.Errorf("field `%s` has invalid tag key in %q: %w", field.Desc.FullName(), tag, err)
				}
				if strings.ContainsRune(t.String(), '`') {
					return nil, fmt.Errorf("field `%s` tag %q cannot contain backtick", field.Desc.FullName(), tag)
				}
				if err = fieldTags.Set(t); err != nil {
					return nil, err
				}
			}
		}
	}
	return fieldTags, nil
}
