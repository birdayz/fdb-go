package fdb

import (
	"slices"

	"fdb.dev/internal/fdbgo/client"
)

// String renders the canonical cluster connection string.
func (cf *ClusterFile) String() string {
	if cf == nil {
		return ""
	}
	return toClientClusterFile(cf).String()
}

// ParseClusterFile reads and parses an fdb.cluster file.
func ParseClusterFile(path string) (*ClusterFile, error) {
	cf, err := client.ParseClusterFile(path)
	if err != nil {
		return nil, err
	}
	return fromClientClusterFile(cf), nil
}

// ParseClusterString parses a cluster connection string.
func ParseClusterString(s string) (*ClusterFile, error) {
	cf, err := client.ParseClusterString(s)
	if err != nil {
		return nil, err
	}
	return fromClientClusterFile(cf), nil
}

func fromClientClusterFile(cf *client.ClusterFile) *ClusterFile {
	if cf == nil {
		return nil
	}
	return &ClusterFile{
		Description:  cf.Description,
		ID:           cf.ID,
		Coordinators: slices.Clone(cf.Coordinators),
		UseTLS:       cf.UseTLS,
	}
}

func toClientClusterFile(cf *ClusterFile) *client.ClusterFile {
	if cf == nil {
		return nil
	}
	return &client.ClusterFile{
		Description:  cf.Description,
		ID:           cf.ID,
		Coordinators: slices.Clone(cf.Coordinators),
		UseTLS:       cf.UseTLS,
	}
}
