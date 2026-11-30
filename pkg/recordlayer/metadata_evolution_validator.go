// Portions derived from FoundationDB Record Layer (
// MetaDataEvolutionValidator.java, RecordMetaData.java, KeyExpression.java,
// IndexValidator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"
	"maps"
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// MetaDataEvolutionValidator validates that schema changes between an old and new
// RecordMetaData are safe. Prevents accidental data corruption from incompatible
// schema evolution.
//
// Matches Java's com.apple.foundationdb.record.metadata.MetaDataEvolutionValidator.
type MetaDataEvolutionValidator struct {
	allowNoVersionChange              bool
	allowIndexRebuilds                bool
	allowUnsplitToSplit               bool
	allowOlderFormerIndexAddedVersion bool
	allowMissingFormerIndexNames      bool
	disallowTypeRenames               bool
	allowNoSinceVersion               bool
	ignoredIndexOptions               map[string]bool

	// Field-rename options, added in Java 4.12 (#4034 / #4119). All default false,
	// so an unconfigured validator rejects every field-name change (legacy behaviour).
	allowFieldRenames           bool
	allowDeprecatedFieldRenames bool
	allowUndeprecatingFields    bool
}

// allowsAnyFieldRenames reports whether any field-rename option is enabled, gating the
// RenameFieldsVisitor rewrite of primary-key/index key expressions. Matches Java's
// MetaDataEvolutionValidator.allowsAnyFieldRenames().
func (v *MetaDataEvolutionValidator) allowsAnyFieldRenames() bool {
	return v.allowFieldRenames || v.allowDeprecatedFieldRenames
}

// fieldDeprecated reports whether a field carries the `deprecated` proto option.
func fieldDeprecated(fd protoreflect.FieldDescriptor) bool {
	opts, ok := fd.Options().(*descriptorpb.FieldOptions)
	if !ok || opts == nil {
		return false
	}
	return opts.GetDeprecated()
}

// MetaDataEvolutionValidatorBuilder builds a MetaDataEvolutionValidator with custom options.
type MetaDataEvolutionValidatorBuilder struct {
	v MetaDataEvolutionValidator
}

// NewMetaDataEvolutionValidator returns a builder for configuring the validator.
func NewMetaDataEvolutionValidator() *MetaDataEvolutionValidatorBuilder {
	return &MetaDataEvolutionValidatorBuilder{}
}

// DefaultMetaDataEvolutionValidator returns the strictest validator (all options false).
// Matches Java's MetaDataEvolutionValidator.getDefaultInstance().
func DefaultMetaDataEvolutionValidator() *MetaDataEvolutionValidator {
	return &MetaDataEvolutionValidator{}
}

// SetAllowNoVersionChange configures whether metadata evolution without a version increase is allowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowNoVersionChange(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowNoVersionChange = v
	return b
}

// SetAllowIndexRebuilds configures whether evolutions that rebuild existing indexes are allowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowIndexRebuilds(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowIndexRebuilds = v
	return b
}

// SetAllowUnsplitToSplit configures whether enabling split-long-records on an unsplit store is allowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowUnsplitToSplit(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowUnsplitToSplit = v
	return b
}

// SetDisallowTypeRenames configures whether renaming record types across versions is disallowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetDisallowTypeRenames(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.disallowTypeRenames = v
	return b
}

// SetAllowOlderFormerIndexAddedVersion configures whether former indexes with an older added version are allowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowOlderFormerIndexAddedVersion(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowOlderFormerIndexAddedVersion = v
	return b
}

// SetAllowMissingFormerIndexNames configures whether a replacing former index may omit its former name and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowMissingFormerIndexNames(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowMissingFormerIndexNames = v
	return b
}

// SetAllowNoSinceVersion configures whether new record types without a since version are allowed and returns the builder.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowNoSinceVersion(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowNoSinceVersion = v
	return b
}

// SetAllowFieldRenames permits any field to be renamed (same field number, new name)
// across a metadata evolution. Matches Java's setAllowFieldRenames.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowFieldRenames(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowFieldRenames = v
	return b
}

// SetAllowDeprecatedFieldRenames permits renaming a field when the old or new field is
// deprecated (a narrower allowance than SetAllowFieldRenames). Matches Java's
// setAllowDeprecatedFieldRenames.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowDeprecatedFieldRenames(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowDeprecatedFieldRenames = v
	return b
}

// SetAllowUndeprecatingFields permits a field that was deprecated to become
// non-deprecated. Matches Java's setAllowUndeprecatingFields.
func (b *MetaDataEvolutionValidatorBuilder) SetAllowUndeprecatingFields(v bool) *MetaDataEvolutionValidatorBuilder {
	b.v.allowUndeprecatingFields = v
	return b
}

// SetIgnoredIndexOptions copies the exact, case-sensitive option names excluded
// from evolution validation. A nil slice clears the set.
func (b *MetaDataEvolutionValidatorBuilder) SetIgnoredIndexOptions(options []string) *MetaDataEvolutionValidatorBuilder {
	b.v.ignoredIndexOptions = make(map[string]bool, len(options))
	for _, option := range options {
		b.v.ignoredIndexOptions[option] = true
	}
	return b
}

// GetIgnoredIndexOptions returns a sorted, independent copy of the ignored names.
func (v *MetaDataEvolutionValidator) GetIgnoredIndexOptions() []string {
	return slices.Sorted(maps.Keys(v.ignoredIndexOptions))
}

// GetIgnoredIndexOptions returns a sorted, independent copy of the ignored names.
func (b *MetaDataEvolutionValidatorBuilder) GetIgnoredIndexOptions() []string {
	return b.v.GetIgnoredIndexOptions()
}

// AsBuilder copies all configuration without sharing mutable option storage.
func (v *MetaDataEvolutionValidator) AsBuilder() *MetaDataEvolutionValidatorBuilder {
	copy := *v
	copy.ignoredIndexOptions = maps.Clone(v.ignoredIndexOptions)
	return &MetaDataEvolutionValidatorBuilder{v: copy}
}

// Build returns a new MetaDataEvolutionValidator configured with the builder's options.
func (b *MetaDataEvolutionValidatorBuilder) Build() *MetaDataEvolutionValidator {
	v := b.v
	v.ignoredIndexOptions = maps.Clone(b.v.ignoredIndexOptions)
	return &v
}

// Validate checks that evolving from oldMetaData to newMetaData is safe.
// Returns nil if the evolution is valid, or an error describing the violation.
// Matches Java's MetaDataEvolutionValidator.validate().
func (v *MetaDataEvolutionValidator) Validate(oldMetaData, newMetaData *RecordMetaData) error {
	// 1. Version check
	if err := v.validateVersion(oldMetaData, newMetaData); err != nil {
		return err
	}

	// 2. Split record changes
	if err := v.validateSplitLongRecords(oldMetaData, newMetaData); err != nil {
		return err
	}

	// Build type rename map before record type and index validation.
	// Matches Java's MetaDataEvolutionValidator.getTypeRenames().
	typeRenames, err := v.getTypeRenames(oldMetaData, newMetaData)
	if err != nil {
		return err
	}

	// 3. Record type validation
	if err := v.validateRecordTypes(oldMetaData, newMetaData, typeRenames); err != nil {
		return err
	}

	// 4. Indexes and former indexes, paired by subspace key.
	if err := v.validateCurrentAndFormerIndexes(oldMetaData, newMetaData, typeRenames); err != nil {
		return err
	}

	return nil
}

// getTypeRenames pairs each old record type with the new one of the union
// field of the same number, as Java's getTypeRenames does
// (MetaDataEvolutionValidator.java:354-377), walking the old union's fields
// in order, so the first renamed type in union order is the one
// disallowTypeRenames names. unionCorrespondence paired every field's message.
func (v *MetaDataEvolutionValidator) getTypeRenames(old, new *RecordMetaData) (map[string]string, error) {
	pairs, err := v.unionCorrespondence(old, new)
	if err != nil {
		return nil, err
	}
	renames := make(map[string]string, len(old.RecordTypes()))
	oldUnion := old.GetUnionDescriptor()
	for i := 0; i < oldUnion.Fields().Len(); i++ {
		oldDesc := oldUnion.Fields().Get(i).Message()
		newDesc := pairs[oldDesc]
		oldName, newName := string(oldDesc.Name()), string(newDesc.Name())
		if v.disallowTypeRenames && oldName != newName {
			return nil, &MetaDataEvolutionError{Message: fmt.Sprintf("record type name changed (old=%q, new=%q)", oldName, newName)}
		}
		renames[oldName] = newName
	}
	return renames, nil
}

// validateVersion is the version check of Java's validate (MetaDataEvolutionValidator
// .java:154): an OLDER new version is refused whatever the options say, and an equal
// one unless allowNoVersionChange. A store opened with metadata older than its header
// fails with StaleMetaDataVersionError, so admitting a downgrade here would leave every
// store of the evolved metadata unopenable.
func (v *MetaDataEvolutionValidator) validateVersion(old, new *RecordMetaData) error {
	if new.Version() < old.Version() || (!v.allowNoVersionChange && new.Version() == old.Version()) {
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("new meta-data does not have newer version than old meta-data (old=%d, new=%d)",
				old.Version(), new.Version()),
		}
	}
	return nil
}

func (v *MetaDataEvolutionValidator) validateSplitLongRecords(old, new *RecordMetaData) error {
	if old.IsSplitLongRecords() && !new.IsSplitLongRecords() {
		return &MetaDataEvolutionError{
			Message: "new meta-data no longer splits long records",
		}
	}
	if !old.IsSplitLongRecords() && new.IsSplitLongRecords() && !v.allowUnsplitToSplit {
		return &MetaDataEvolutionError{
			Message: "new meta-data splits long records",
		}
	}
	return nil
}

// validateUnion checks the union descriptor for record type splits, merges, and removals.
// Ensures a one-to-one mapping between old and new record types in the union.
// Matches Java's MetaDataEvolutionValidator.validateUnion().
func (v *MetaDataEvolutionValidator) validateUnion(old, new *RecordMetaData) error {
	_, err := v.unionCorrespondence(old, new)
	return err
}

func (v *MetaDataEvolutionValidator) unionCorrespondence(old, new *RecordMetaData) (map[protoreflect.MessageDescriptor]protoreflect.MessageDescriptor, error) {
	oldUnion, newUnion := old.GetUnionDescriptor(), new.GetUnionDescriptor()
	if oldUnion == nil || newUnion == nil {
		// Every built RecordMetaData has a union (the builder refuses a records
		// file without one, "Union descriptor is required"), as every Java one
		// has; only a zero-value RecordMetaData, never built, lacks it.
		return nil, &MetaDataEvolutionError{Message: "meta-data has no union descriptor (it was not built by RecordMetaDataBuilder)"}
	}
	return v.unionDescriptorCorrespondence(oldUnion, newUnion)
}

// unionDescriptorCorrespondence is validateUnion over the two union descriptors
// (MetaDataEvolutionValidator.validateUnion(Descriptor, Descriptor)), which
// RecordMetaDataBuilder also runs on a local file descriptor.
func (v *MetaDataEvolutionValidator) unionDescriptorCorrespondence(oldUnion, newUnion protoreflect.MessageDescriptor) (map[protoreflect.MessageDescriptor]protoreflect.MessageDescriptor, error) {
	oldToNew := make(map[protoreflect.MessageDescriptor]protoreflect.MessageDescriptor)
	newToOld := make(map[protoreflect.MessageDescriptor]protoreflect.MessageDescriptor)
	seen := make(map[descriptorPair]bool)
	for i := 0; i < oldUnion.Fields().Len(); i++ {
		oldField := oldUnion.Fields().Get(i)
		if oldField.Kind() != protoreflect.MessageKind {
			return nil, &MetaDataEvolutionError{Message: "field in union is not a message type"}
		}
		newField := newUnion.Fields().ByNumber(oldField.Number())
		if newField == nil {
			return nil, &MetaDataEvolutionError{Message: "record type removed from union: " + string(oldField.Message().Name())}
		}
		if newField.Kind() != protoreflect.MessageKind {
			return nil, &MetaDataEvolutionError{Message: "field in new union is not a message type"}
		}
		oldDesc, newDesc := oldField.Message(), newField.Message()
		if prior := oldToNew[oldDesc]; prior != nil && prior != newDesc {
			return nil, &MetaDataEvolutionError{Message: "record type corresponds to multiple types in new meta-data"}
		}
		if prior := newToOld[newDesc]; prior != nil && prior != oldDesc {
			return nil, &MetaDataEvolutionError{Message: "record type corresponds to multiple types in old meta-data"}
		}
		oldToNew[oldDesc], newToOld[newDesc] = newDesc, oldDesc
		if err := v.validateMessageDescriptor(oldDesc, newDesc, seen); err != nil {
			return nil, err
		}
	}
	return oldToNew, nil
}

// validateRecordTypes is Java's method of the same name
// (MetaDataEvolutionValidator.java:376-438), in its order: a removed type, then
// the since version, the primary key and the record type key of each old type,
// then the since version of each new one. Java walks its HashMaps; Go walks the
// names sorted, so which of several violations is named does not depend on map
// order.
func (v *MetaDataEvolutionValidator) validateRecordTypes(old, new *RecordMetaData, typeRenames map[string]string) error {
	oldTypes := old.RecordTypes()
	for _, name := range slices.Sorted(maps.Keys(oldTypes)) {
		oldRT := oldTypes[name]
		newName := typeRenames[name]
		newRT := new.GetRecordType(newName)
		if newRT == nil {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("record type removed from meta-data (old=%q, new=%q)", name, newName),
			}
		}

		// SinceVersion must not change on existing record types.
		if oldRT.SinceVersion != newRT.SinceVersion {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("record type since version changed (record type=%q, old=%d, new=%d)",
					newName, oldRT.SinceVersion, newRT.SinceVersion),
			}
		}

		// Primary key must not change
		if err := v.comparePrimaryKeys(newName, oldRT, newRT); err != nil {
			return err
		}

		// Record type key must not change. Compared by key identity: a change
		// from []byte("k") to "k" moves every record of the type to a
		// different key space, so it is exactly the kind of change this
		// check exists to refuse, and a folding comparison called it equal.
		oldKeyID, oldKeyOK := recordTypeKeyIdentity(oldRT.GetRecordTypeKey())
		newKeyID, newKeyOK := recordTypeKeyIdentity(newRT.GetRecordTypeKey())
		if !oldKeyOK || !newKeyOK || oldKeyID != newKeyID {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("record type key changed (record type=%q, old=%v, new=%v)",
					newName, oldRT.GetRecordTypeKey(), newRT.GetRecordTypeKey()),
			}
		}
	}

	// Build set of new names that correspond to old types (via rename map).
	olderNames := make(map[string]bool, len(oldTypes))
	for _, newName := range typeRenames {
		olderNames[newName] = true
	}

	// Validate new record types have SinceVersion set.
	newTypes := new.RecordTypes()
	for _, name := range slices.Sorted(maps.Keys(newTypes)) {
		newRT := newTypes[name]
		if olderNames[name] {
			continue // Existing type, already validated above
		}
		if newRT.SinceVersion == 0 {
			if !v.allowNoSinceVersion {
				return &MetaDataEvolutionError{
					Message: fmt.Sprintf("new record type is missing since version (record type=%q)", name),
				}
			}
		} else if newRT.SinceVersion <= old.Version() {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("new record type has since version older than old meta-data (record type=%q, since=%d, old=%d)",
					name, newRT.SinceVersion, old.Version()),
			}
		}
	}

	return nil
}

func (v *MetaDataEvolutionValidator) comparePrimaryKeys(name string, oldRT, newRT *RecordType) error {
	oldPK := oldRT.PrimaryKey
	newPK := newRT.PrimaryKey

	if oldPK == nil && newPK == nil {
		return nil
	}
	if oldPK == nil || newPK == nil {
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("record type primary key changed (record type=%q)", name),
		}
	}

	// The primary key must be unchanged, modulo allowed field renames. When renames are
	// allowed, rewrite the old key expression onto the new descriptor and compare that.
	// Matches Java's MetaDataEvolutionValidator.validateRecordTypes lines 397-416.
	expectedPK := oldPK
	if v.allowsAnyFieldRenames() && oldRT.Descriptor != nil && newRT.Descriptor != nil {
		renamed, err := renameFields(oldPK, oldRT.Descriptor, newRT.Descriptor)
		if err != nil {
			return err
		}
		expectedPK = renamed
	}

	// Compared by keyExpressionEquals, Java's KeyExpression.equals, as the
	// index roots are (validateIndex).
	if !keyExpressionEquals(expectedPK, newPK) {
		// Distinguish "the key genuinely changed" from "a rename was required but the new
		// key doesn't match the rewritten one" — matching Java's two-message split.
		if keyExpressionEquals(expectedPK, oldPK) {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("record type primary key changed (record type=%q)", name),
			}
		}
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("record type primary key does not match required (record type=%q, after field renames)", name),
		}
	}
	return nil
}

// ValidateEvolution is a convenience function using the default (strictest) validator.
func ValidateEvolution(oldMetaData, newMetaData *RecordMetaData) error {
	return DefaultMetaDataEvolutionValidator().Validate(oldMetaData, newMetaData)
}
