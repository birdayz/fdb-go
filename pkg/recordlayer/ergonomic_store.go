package recordlayer

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// StoreOption configures a StoreBuilder when opening or creating a record store.
type StoreOption func(*StoreBuilder)

// WithSerializer configures the store to read and write records through s.
func WithSerializer(s *TransformedRecordSerializer) StoreOption {
	return func(b *StoreBuilder) {
		b.SetSerializer(s)
	}
}

// WithFormatVersion pins the maximum format version the store opens at.
func WithFormatVersion(version int32) StoreOption {
	return func(b *StoreBuilder) {
		b.SetFormatVersion(version)
	}
}

// WithExistenceCheck configures the store existence check enforced during open.
// Note that ExistenceCheckErrorIfExists is only valid with CreateOrOpenStore
// (or StoreBuilder.Create / StoreBuilder.CreateOrOpen), not OpenStore / Open.
func WithExistenceCheck(check StoreExistenceCheck) StoreOption {
	return func(b *StoreBuilder) {
		b.SetExistenceCheck(check)
	}
}

// WithIndexRebuildPolicy configures how newly added indexes are rebuilt when
// the metadata version advances on store open.
func WithIndexRebuildPolicy(policy IndexRebuildPolicy) StoreOption {
	return func(b *StoreBuilder) {
		b.SetIndexRebuildPolicy(policy)
	}
}

// WithMaintainers registers instance-scoped index maintainer factories on the
// store and may be passed multiple times to accumulate factories.
//
// Instance-scoped factories govern store-time index maintenance and online
// indexing on that store (checked before the global registry for non-built-in
// index types; built-in index types always use their canonical maintainers).
// Metadata build-time option validation (RecordMetaDataBuilder.Build) still
// consults the global registry via RegisterIndexMaintainerFactory.
func WithMaintainers(factories ...IndexMaintainerFactory) StoreOption {
	return func(b *StoreBuilder) {
		b.addMaintainerFactories(factories...)
	}
}

// WithSkipPossiblyRebuild disables automatic index rebuild checks during store
// open or create-or-open.
func WithSkipPossiblyRebuild() StoreOption {
	return func(b *StoreBuilder) {
		b.SetSkipPossiblyRebuild(true)
	}
}

// OpenStore opens an existing FDBRecordStore using the supplied context,
// metadata, subspace, and functional options.
func OpenStore(
	ctx context.Context,
	rctx *FDBRecordContext,
	md *RecordMetaData,
	ss subspace.Subspace,
	opts ...StoreOption,
) (*FDBRecordStore, error) {
	b, err := prepareStoreBuilder(ctx, rctx, md, ss, opts...)
	if err != nil {
		return nil, err
	}
	return b.Open()
}

// CreateOrOpenStore creates or opens an FDBRecordStore using the supplied
// context, metadata, subspace, and functional options.
func CreateOrOpenStore(
	ctx context.Context,
	rctx *FDBRecordContext,
	md *RecordMetaData,
	ss subspace.Subspace,
	opts ...StoreOption,
) (*FDBRecordStore, error) {
	b, err := prepareStoreBuilder(ctx, rctx, md, ss, opts...)
	if err != nil {
		return nil, err
	}
	return b.CreateOrOpen()
}

// OpenTypedStore opens an existing TypedFDBRecordStore[T], automatically
// resolving the record type in md whose protobuf message descriptor matches T.
func OpenTypedStore[T proto.Message](
	ctx context.Context,
	rctx *FDBRecordContext,
	md *RecordMetaData,
	ss subspace.Subspace,
	opts ...StoreOption,
) (*TypedFDBRecordStore[T], error) {
	rt, err := resolveRecordTypeForMessage[T](md)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(ctx, rctx, md, ss, opts...)
	if err != nil {
		return nil, err
	}
	return NewTypedRecordStore[T](store, rt)
}

// CreateOrOpenTypedStore creates or opens a TypedFDBRecordStore[T],
// automatically resolving the record type in md whose protobuf message
// descriptor matches T.
func CreateOrOpenTypedStore[T proto.Message](
	ctx context.Context,
	rctx *FDBRecordContext,
	md *RecordMetaData,
	ss subspace.Subspace,
	opts ...StoreOption,
) (*TypedFDBRecordStore[T], error) {
	rt, err := resolveRecordTypeForMessage[T](md)
	if err != nil {
		return nil, err
	}
	store, err := CreateOrOpenStore(ctx, rctx, md, ss, opts...)
	if err != nil {
		return nil, err
	}
	return NewTypedRecordStore[T](store, rt)
}

func prepareStoreBuilder(
	ctx context.Context,
	rctx *FDBRecordContext,
	md *RecordMetaData,
	ss subspace.Subspace,
	opts ...StoreOption,
) (*StoreBuilder, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	b := NewStoreBuilder().
		SetContext(rctx).
		SetMetaDataProvider(md).
		SetSubspace(ss)
	if rctx != nil && rctx.GetDatabase() != nil {
		b.SetDatabase(rctx.GetDatabase())
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b, nil
}

func resolveRecordTypeForMessage[T proto.Message](md *RecordMetaData) (*RecordType, error) {
	if md == nil {
		return nil, fmt.Errorf("recordlayer: metadata must not be nil")
	}
	var zero T
	if any(zero) == nil {
		return nil, fmt.Errorf("recordlayer: cannot infer record type from interface type parameter; use a concrete proto.Message pointer type")
	}
	if _, isDynamic := any(zero).(*dynamicpb.Message); isDynamic {
		return nil, fmt.Errorf("recordlayer: cannot infer record type from *dynamicpb.Message; use OpenStore or GetTypedRecordStore instead")
	}
	desc := zero.ProtoReflect().Descriptor()
	if desc == nil || desc.FullName() == "" {
		return nil, fmt.Errorf("recordlayer: protobuf message %T has no valid descriptor", zero)
	}
	fullName := desc.FullName()

	var matches []*RecordType
	for _, rt := range md.RecordTypes() {
		if rt != nil && rt.Descriptor != nil && rt.Descriptor.FullName() == fullName {
			matches = append(matches, rt)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("recordlayer: no record type in metadata matches protobuf message %q", fullName)
	case 1:
		return matches[0], nil
	default:
		names := make([]string, len(matches))
		for i, rt := range matches {
			names[i] = rt.Name
		}
		sort.Strings(names)
		return nil, fmt.Errorf("recordlayer: %d record types in metadata match protobuf message %q (%s)",
			len(matches), fullName, strings.Join(names, ", "))
	}
}

// MetaDataOption configures a RecordMetaDataBuilder when building metadata.
type MetaDataOption func(*RecordMetaDataBuilder)

// WithRecordPrimaryKey sets the primary key expression for recordType.
func WithRecordPrimaryKey(recordType string, pk KeyExpression) MetaDataOption {
	return func(b *RecordMetaDataBuilder) {
		b.GetRecordType(recordType).SetPrimaryKey(pk)
	}
}

// WithIndex adds a secondary index to recordType.
func WithIndex(recordType string, index *Index) MetaDataOption {
	return func(b *RecordMetaDataBuilder) {
		b.AddIndex(recordType, index)
	}
}

// WithMetaDataVersion sets the schema version on the metadata builder.
func WithMetaDataVersion(v int) MetaDataOption {
	return func(b *RecordMetaDataBuilder) {
		b.SetVersion(v)
	}
}

// WithStoreRecordVersions enables or disables automatic record versioning.
func WithStoreRecordVersions(enabled bool) MetaDataOption {
	return func(b *RecordMetaDataBuilder) {
		b.SetStoreRecordVersions(enabled)
	}
}

// WithSplitLongRecords enables or disables splitting records larger than 100KB.
func WithSplitLongRecords(enabled bool) MetaDataOption {
	return func(b *RecordMetaDataBuilder) {
		b.SetSplitLongRecords(enabled)
	}
}

// BuildMetaData builds a RecordMetaData from fd using the given functional options.
func BuildMetaData(fd protoreflect.FileDescriptor, opts ...MetaDataOption) (*RecordMetaData, error) {
	if fd == nil {
		return nil, &MetaDataError{Message: "file descriptor must not be nil"}
	}
	b := NewRecordMetaDataBuilder().SetRecords(fd)
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b.Build()
}
