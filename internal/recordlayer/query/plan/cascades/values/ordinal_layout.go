package values

// OrdinalTileKind identifies how a consecutive range of fields is physically
// represented inside one record carrier.
type OrdinalTileKind uint8

const (
	OrdinalTileInvalid OrdinalTileKind = iota
	OrdinalTileFlat
	OrdinalTileNested
)

// OrdinalTileSpec is mutable construction input. NewOrdinalLayout snapshots
// Parent and never retains this value.
type OrdinalTileSpec struct {
	Parent []int
	Start  int
	Width  int
	Kind   OrdinalTileKind
}

// OrdinalWindowSpec declares where one exact source object is represented in
// the carrier. Exactly one of ObjectPath and FieldPaths must be non-nil.
type OrdinalWindowSpec struct {
	Source        QuantifiedObjectValue
	ObjectPath    []int
	FieldPaths    [][]int
	NullSupplying bool
}

// OrdinalCarrierKind distinguishes record carriers from scalar carriers.
type OrdinalCarrierKind uint8

const (
	OrdinalCarrierInvalid OrdinalCarrierKind = iota
	OrdinalCarrierRecord
	OrdinalCarrierScalar
)

// OrdinalLayout is the immutable physical description of one evaluation
// phase. Its concrete representation is values-owned and exact-recognized at
// every purpose API.
type OrdinalLayout interface {
	Carrier() QuantifiedObjectValue
	CarrierKind() OrdinalCarrierKind
	// WindowSources returns the exact local source objects retained inside the
	// carrier. The returned slice is an immutable-view copy; each QOV remains
	// values-owned and can be passed back to exact binding APIs.
	WindowSources() []QuantifiedObjectValue
	// NullSupplyingWindowSources returns, IN WINDOW ORDER, the sources whose
	// match state a binder requires and cannot infer. It exists so a component
	// that must CARRY that state across a boundary — a continuation, a spill —
	// can enumerate exactly the sources it has to carry, in an order both sides
	// agree on without naming anything. Row contents cannot substitute: a
	// matched row of all-NULL columns and an unmatched row are identical in the
	// slots and different in meaning.
	NullSupplyingWindowSources() []QuantifiedObjectValue
	RawEqual(OrdinalLayout) bool
	EqualUnderAliases(OrdinalLayout, AliasMap) bool
	AliasFreeHash() uint64
	isOrdinalLayoutView()
}

type ordinalTile struct {
	parent []int
	start  int
	width  int
	kind   OrdinalTileKind
}

type ordinalWindow struct {
	source        *quantifiedObjectValue
	objectPath    []int
	fieldPaths    [][]int
	nullSupplying bool
}

type ordinalLayout struct {
	carrier     *quantifiedObjectValue
	carrierKind OrdinalCarrierKind
	tiles       []ordinalTile
	windows     []ordinalWindow
	bySource    map[CorrelationIdentifier]int
	hash        uint64
}

func (*ordinalLayout) isOrdinalLayoutView() {}

func (l *ordinalLayout) Carrier() QuantifiedObjectValue {
	if l == nil {
		return nil
	}
	return l.carrier
}

func (l *ordinalLayout) CarrierKind() OrdinalCarrierKind {
	if l == nil {
		return OrdinalCarrierInvalid
	}
	return l.carrierKind
}

func (l *ordinalLayout) WindowSources() []QuantifiedObjectValue {
	if l == nil || len(l.windows) == 0 {
		return nil
	}
	result := make([]QuantifiedObjectValue, len(l.windows))
	for i := range l.windows {
		result[i] = l.windows[i].source
	}
	return result
}

func (l *ordinalLayout) NullSupplyingWindowSources() []QuantifiedObjectValue {
	if l == nil || len(l.windows) == 0 {
		return nil
	}
	var result []QuantifiedObjectValue
	for i := range l.windows {
		if l.windows[i].nullSupplying {
			result = append(result, l.windows[i].source)
		}
	}
	return result
}

func (l *ordinalLayout) AliasFreeHash() uint64 {
	if l == nil {
		return 0
	}
	return l.hash
}

// NewOrdinalLayout validates and snapshots a record-carrier layout.
func NewOrdinalLayout(
	carrier QuantifiedObjectValue,
	tiles []OrdinalTileSpec,
	windows []OrdinalWindowSpec,
) (OrdinalLayout, error) {
	exactCarrier, err := exactLayoutQOV(carrier, "layout.carrier")
	if err != nil {
		return nil, err
	}
	if !exactCarrier.correlation.isCurrent() {
		return nil, resolutionError(CorrelationKindMismatch, "layout.carrier", "layout carrier must be tagged current")
	}
	if exactCarrier.flowed.code != TypeCodeRecord || exactCarrier.flowed.anyRecord {
		return nil, resolutionError(LayoutNonRecordCarrier, "layout.carrier", "record layout requires a concrete record carrier")
	}

	exactTiles, err := validateOrdinalTiles(exactCarrier.flowed, tiles)
	if err != nil {
		return nil, err
	}
	exactWindows, bySource, err := validateOrdinalWindows(exactCarrier.flowed, windows)
	if err != nil {
		return nil, err
	}
	// The layout knows where every source's columns sit; the carrier — the value
	// everything downstream RE-MINTS from — did not say so. Express the
	// boundaries on the carrier so they survive that re-mint.
	//
	// NewQuantifiedObjectValue snapshots its source layout from the type it is
	// handed, and building one QOV from another's FlowedType is the normal way
	// rows are carried across a plan. Without boundaries here, the merged row
	// arrives downstream having forgotten them — and a forgotten boundary does
	// not read as "no legs", it reads as ONE run spanning the whole concat keyed
	// by the box's correlation (its rightmost leaf, per sourceBinding). A
	// qualified read then resolves at runOffset+ordinal, inside the FIRST leg.
	// Measured on `FOA FULL OUTER FOB`: `FOB.K` read FOA's K.
	//
	// Identity is untouched: legs are not recorded by SnapshotExactType and not
	// compared by RecordType.Equals, so this adds physical information only.
	exactCarrier = carrierWithWindowLegs(exactCarrier, exactWindows)
	layout := &ordinalLayout{
		carrier:     exactCarrier,
		carrierKind: OrdinalCarrierRecord,
		tiles:       exactTiles,
		windows:     exactWindows,
		bySource:    bySource,
	}
	layout.hash = hashOrdinalLayout(layout)
	return layout, nil
}

// NewScalarOrdinalLayout validates an exact scalar current carrier. Scalar
// layouts deliberately contain neither tiles nor source windows.
func NewScalarOrdinalLayout(carrier QuantifiedObjectValue) (OrdinalLayout, error) {
	exactCarrier, err := exactLayoutQOV(carrier, "layout.carrier")
	if err != nil {
		return nil, err
	}
	if !exactCarrier.correlation.isCurrent() {
		return nil, resolutionError(CorrelationKindMismatch, "layout.carrier", "layout carrier must be tagged current")
	}
	if exactCarrier.flowed.code == TypeCodeRecord {
		return nil, resolutionError(LayoutNonRecordCarrier, "layout.carrier", "scalar layout cannot carry a record")
	}
	layout := &ordinalLayout{
		carrier:     exactCarrier,
		carrierKind: OrdinalCarrierScalar,
		bySource:    make(map[CorrelationIdentifier]int),
	}
	layout.hash = hashOrdinalLayout(layout)
	return layout, nil
}

// NewOrdinalLayoutForCarrierType is the purpose factory for an owner that has
// not yet published its current QOV. It snapshots typ, privately mints the
// exact current handle, and atomically validates the layout around that handle.
// The handle is exposed only as layout.Carrier().
func NewOrdinalLayoutForCarrierType(
	typ Type,
	tiles []OrdinalTileSpec,
	windows []OrdinalWindowSpec,
) (OrdinalLayout, error) {
	carrier, err := newCurrentQOVForLayout(typ)
	if err != nil {
		return nil, err
	}
	return NewOrdinalLayout(carrier, tiles, windows)
}

// NewScalarOrdinalLayoutForCarrierType is the scalar counterpart of
// NewOrdinalLayoutForCarrierType.
func NewScalarOrdinalLayoutForCarrierType(typ Type) (OrdinalLayout, error) {
	carrier, err := newCurrentQOVForLayout(typ)
	if err != nil {
		return nil, err
	}
	return NewScalarOrdinalLayout(carrier)
}

func newCurrentQOVForLayout(typ Type) (*quantifiedObjectValue, error) {
	handle, err := SnapshotExactType(typ)
	if err != nil {
		return nil, err
	}
	exact := handle.(*exactType)
	if exact.code == TypeCodeNull || exact.code == TypeCodeRelation {
		return nil, resolutionError(TypeMalformedCode, "layout.carrier", "layout carrier must be an object or scalar exact type")
	}
	return &quantifiedObjectValue{correlation: CurrentCorrelation(), flowed: exact}, nil
}

func exactLayoutQOV(view QuantifiedObjectValue, path string) (*quantifiedObjectValue, error) {
	concrete, ok := view.(*quantifiedObjectValue)
	if !ok || concrete == nil || concrete.flowed == nil || concrete.correlation.IsZero() {
		return nil, resolutionError(CorrelationForeignValue, path, "QOV is not a values-owned exact value")
	}
	return concrete, nil
}

func exactOrdinalLayout(view OrdinalLayout) (*ordinalLayout, bool) {
	concrete, ok := view.(*ordinalLayout)
	return concrete, ok && concrete != nil && concrete.carrier != nil && concrete.carrier.flowed != nil
}

// ValidateOrdinalLayoutAdmission exact-recognizes a layout without invoking
// methods on a hostile interface implementation.
func ValidateOrdinalLayoutAdmission(view OrdinalLayout) error {
	if _, ok := exactOrdinalLayout(view); !ok {
		return resolutionError(LayoutForeignValue, "layout", "layout is not a values-owned exact layout")
	}
	return nil
}

// IsCanonicalCurrentOnlyOrdinalLayout reports whether layout carries only its
// tagged-current object and therefore needs no retained-source bindings or
// per-row window presence. Record tile shape may be flat or nested: both are
// canonical carrier-relative addressing once source windows are absent.
//
// A valid windowed layout returns (false, nil). Foreign, nil, and typed-nil
// views fail loudly before any interface method is invoked, matching the other
// layout purpose APIs.
func IsCanonicalCurrentOnlyOrdinalLayout(layout OrdinalLayout) (bool, error) {
	exact, ok := exactOrdinalLayout(layout)
	if !ok {
		return false, resolutionError(LayoutForeignValue, "layout", "layout is not a values-owned exact layout")
	}
	return len(exact.windows) == 0, nil
}

// LayoutProvides reports whether layout contains the exact source window. A
// missing window is a typed optional physical miss, not an untyped false.
func LayoutProvides(layout OrdinalLayout, source QuantifiedObjectValue) (bool, error) {
	exactLayout, ok := exactOrdinalLayout(layout)
	if !ok {
		return false, resolutionError(LayoutForeignValue, "layout", "layout is not a values-owned exact layout")
	}
	exactSource, err := exactLayoutQOV(source, "layout.source")
	if err != nil {
		return false, err
	}
	if exactSource.correlation.isCurrent() {
		return false, resolutionError(CorrelationKindMismatch, "layout.source", "current cannot be a window source")
	}
	index, present := exactLayout.bySource[exactSource.correlation]
	if !present {
		return false, resolutionError(LayoutSourceNotProvided, "layout.source", "layout does not provide this source")
	}
	if !exactTypesEqual(exactLayout.windows[index].source.flowed, exactSource.flowed) {
		return false, resolutionError(CorrelationTypeConflict, "layout.source", "provided correlation has a different exact type")
	}
	return true, nil
}

// LayoutWindowWithin reports whether every carrier path of source's window
// lies inside parent's window: a source buried in a retained box leg, which a
// join may publish without its child binding that source on its own.
func LayoutWindowWithin(layout OrdinalLayout, source, parent QuantifiedObjectValue) (bool, error) {
	exactLayout, ok := exactOrdinalLayout(layout)
	if !ok {
		return false, resolutionError(LayoutForeignValue, "layout", "layout is not a values-owned exact layout")
	}
	window := func(view QuantifiedObjectValue, path string) (*ordinalWindow, error) {
		exactSource, err := exactLayoutQOV(view, path)
		if err != nil {
			return nil, err
		}
		index, present := exactLayout.bySource[exactSource.correlation]
		if !present {
			return nil, resolutionError(LayoutSourceNotProvided, path, "layout does not provide this source")
		}
		found := &exactLayout.windows[index]
		if !exactTypesEqual(found.source.flowed, exactSource.flowed) {
			return nil, resolutionError(CorrelationTypeConflict, path, "provided correlation has a different exact type")
		}
		return found, nil
	}
	inner, err := window(source, "layout.source")
	if err != nil {
		return false, err
	}
	outer, err := window(parent, "layout.parent")
	if err != nil {
		return false, err
	}
	if inner == outer {
		return false, nil
	}
	paths := func(w *ordinalWindow) [][]int {
		if w.objectPath != nil {
			return [][]int{w.objectPath}
		}
		return w.fieldPaths
	}
	parentPaths := paths(outer)
	for _, candidate := range paths(inner) {
		covered := false
		for _, prefix := range parentPaths {
			if ordinalPathHasPrefix(candidate, prefix) {
				covered = true
				break
			}
		}
		if !covered {
			return false, nil
		}
	}
	return true, nil
}

// LayoutWindowNullSupplying reports whether one exact local source window is
// null-supplying. This is physical layout authority: record nullability alone
// cannot distinguish a retained nullable value from a source which was absent
// because an outer-join edge did not match.
func LayoutWindowNullSupplying(layout OrdinalLayout, source QuantifiedObjectValue) (bool, error) {
	exactLayout, ok := exactOrdinalLayout(layout)
	if !ok {
		return false, resolutionError(LayoutForeignValue, "layout", "layout is not a values-owned exact layout")
	}
	exactSource, err := exactLayoutQOV(source, "layout.source")
	if err != nil {
		return false, err
	}
	if exactSource.correlation.isCurrent() {
		return false, resolutionError(CorrelationKindMismatch, "layout.source", "current cannot be a window source")
	}
	index, present := exactLayout.bySource[exactSource.correlation]
	if !present {
		return false, resolutionError(LayoutSourceNotProvided, "layout.source", "layout does not provide this source")
	}
	window := &exactLayout.windows[index]
	if !exactTypesEqual(window.source.flowed, exactSource.flowed) {
		return false, resolutionError(CorrelationTypeConflict, "layout.source", "provided correlation has a different exact type")
	}
	return window.nullSupplying, nil
}
