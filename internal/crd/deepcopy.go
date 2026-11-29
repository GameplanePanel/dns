package crd

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Hand-written deep copies (controller-gen is not used in this repository).

// DeepCopyObject implements runtime.Object.
func (in *DNSZone) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyObject implements runtime.Object.
func (in *DNSZoneList) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyObject implements runtime.Object.
func (in *DNSRecordSet) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopyObject implements runtime.Object.
func (in *DNSRecordSetList) DeepCopyObject() runtime.Object { return in.DeepCopy() }

// DeepCopy returns an independent copy of z.
func (in *DNSZone) DeepCopy() *DNSZone {
	if in == nil {
		return nil
	}
	out := new(DNSZone)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies z into out.
func (in *DNSZone) DeepCopyInto(out *DNSZone) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.deepCopyInto(&out.Spec)
	in.Status.deepCopyInto(&out.Status)
}

func (in *DNSZoneSpec) deepCopyInto(out *DNSZoneSpec) {
	*out = *in
	if in.Hosted != nil {
		h := new(HostedSpec)
		in.Hosted.deepCopyInto(h)
		out.Hosted = h
	}
}

func (in *HostedSpec) deepCopyInto(out *HostedSpec) {
	*out = *in
	out.Nameservers = copyStrings(in.Nameservers)
	if in.Secondaries != nil {
		out.Secondaries = make([]SecondarySpec, len(in.Secondaries))
		copy(out.Secondaries, in.Secondaries) // SecondarySpec holds only strings
	}
}

func (in *DNSZoneStatus) deepCopyInto(out *DNSZoneStatus) {
	*out = *in
	if in.LastSyncTime != nil {
		t := *in.LastSyncTime
		out.LastSyncTime = &t
	}
	if in.Journal != nil {
		out.Journal = make([]JournalEntry, len(in.Journal))
		for i := range in.Journal {
			in.Journal[i].deepCopyInto(&out.Journal[i])
		}
	}
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

func (in *JournalEntry) deepCopyInto(out *JournalEntry) {
	*out = *in
	out.Added = deepCopyRecordSpecs(in.Added)
	out.Removed = deepCopyRecordSpecs(in.Removed)
}

func deepCopyRecordSpecs(in []RecordSpec) []RecordSpec {
	if in == nil {
		return nil
	}
	out := make([]RecordSpec, len(in))
	for i := range in {
		in[i].deepCopyInto(&out[i])
	}
	return out
}

// DeepCopy returns an independent copy of z.
func (in *DNSZoneList) DeepCopy() *DNSZoneList {
	if in == nil {
		return nil
	}
	out := new(DNSZoneList)
	*out = *in
	out.ListMeta = in.ListMeta
	if in.Items != nil {
		out.Items = make([]DNSZone, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
	return out
}

// DeepCopy returns an independent copy of r.
func (in *DNSRecordSet) DeepCopy() *DNSRecordSet {
	if in == nil {
		return nil
	}
	out := new(DNSRecordSet)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies r into out.
func (in *DNSRecordSet) DeepCopyInto(out *DNSRecordSet) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.deepCopyInto(&out.Spec)
	in.Status.deepCopyInto(&out.Status)
}

func (in *DNSRecordSetSpec) deepCopyInto(out *DNSRecordSetSpec) {
	*out = *in
	if in.Records != nil {
		out.Records = make([]RecordSpec, len(in.Records))
		for i := range in.Records {
			in.Records[i].deepCopyInto(&out.Records[i])
		}
	}
}

func (in *RecordSpec) deepCopyInto(out *RecordSpec) {
	*out = *in
	out.Values = copyStrings(in.Values)
}

func (in *DNSRecordSetStatus) deepCopyInto(out *DNSRecordSetStatus) {
	*out = *in
	if in.Records != nil {
		out.Records = make([]RecordStatus, len(in.Records))
		for i := range in.Records {
			in.Records[i].deepCopyInto(&out.Records[i])
		}
	}
}

func (in *RecordStatus) deepCopyInto(out *RecordStatus) {
	*out = *in
	out.AppliedValues = copyStrings(in.AppliedValues)
	if in.LastAppliedTime != nil {
		t := *in.LastAppliedTime
		out.LastAppliedTime = &t
	}
}

// DeepCopy returns an independent copy of l.
func (in *DNSRecordSetList) DeepCopy() *DNSRecordSetList {
	if in == nil {
		return nil
	}
	out := new(DNSRecordSetList)
	*out = *in
	out.ListMeta = in.ListMeta
	if in.Items != nil {
		out.Items = make([]DNSRecordSet, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
	return out
}

func copyStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
