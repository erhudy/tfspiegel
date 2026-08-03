package main

// commonReconcileWantedProviderInstances works out what needs downloading:
// everything wanted that is not already valid in storage.
//
// invalidPSIBs is deliberately not consulted. Every invalid entry worth
// re-downloading is by definition also in wantedProviderInstances, and the ones
// that are not wanted - a version excluded via skip_versions, or narrowed out of
// version_range - must not be re-downloaded just because their stored copy went
// bad. Those are dropped from the catalog by the caller instead.
func commonReconcileWantedProviderInstances(
	validPSIBs []ProviderSpecificInstanceBinary,
	invalidPSIBs []ProviderSpecificInstanceBinary,
	wantedProviderInstances []ProviderSpecificInstance,
) (reconciledPIs []ProviderSpecificInstance) {
	dedupe := make(map[ProviderSpecificInstance]struct{}, len(wantedProviderInstances))
	for _, x := range wantedProviderInstances {
		dedupe[x] = struct{}{}
	}
	for _, x := range validPSIBs {
		delete(dedupe, x.ProviderSpecificInstance)
	}

	var retval []ProviderSpecificInstance
	for k := range dedupe {
		retval = append(retval, k)
	}
	return retval
}
