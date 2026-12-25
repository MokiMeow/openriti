// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"fmt"
	"strings"
	"time"

	"github.com/openriti-platform/openriti/internal/openriti-api/api/gen"
	"github.com/openriti-platform/openriti/internal/riti/resources/client"
)

const (
	// deletionCheckTimeout is how long a delete command waits for the object to go away.
	// A plane with nothing blocking it takes a little over a second to finalize.
	deletionCheckTimeout  = 3 * time.Second
	deletionCheckInterval = 250 * time.Millisecond

	conditionFinalizing   = "Finalizing"
	reasonDeletionBlocked = "DeletionBlocked"
	deletionBlockedPrefix = "Deletion blocked: "
)

// PrintDeletionResult reads an object back after its delete call was accepted and prints whether
// it is gone, blocked, or still being cleaned up. The delete call itself succeeded, so a failure
// to read the object back is reported in the output and not returned.
func PrintDeletionResult(kind, name string, get func() (gen.ObjectMeta, *[]gen.Condition, error)) {
	deadline := time.Now().Add(deletionCheckTimeout)
	for {
		metadata, conditions, err := get()
		switch {
		case client.IsNotFound(err):
			fmt.Printf("%s '%s' deleted\n", kind, name)
			return
		case err != nil:
			fmt.Printf("%s '%s' deletion requested; could not check whether it is gone: %v\n", kind, name, err)
			return
		}

		if reason := deletionBlockedReason(conditions); reason != "" {
			fmt.Printf("%s '%s' deletion requested; waiting: %s\n", kind, name, reason)
			return
		}
		if !time.Now().Before(deadline) {
			if metadata.DeletionTimestamp == nil {
				// The old object is gone and another one now has its name. This is not decided
				// earlier, as a read right after the delete can still return the old state.
				fmt.Printf("%s '%s' deleted\n", kind, name)
				return
			}
			fmt.Printf("%s '%s' deletion requested; cleanup is still in progress\n", kind, name)
			return
		}
		time.Sleep(deletionCheckInterval)
	}
}

// FormatAgeOrTerminating returns the age of an object, marked when the object is being deleted.
func FormatAgeOrTerminating(metadata gen.ObjectMeta) string {
	age := ""
	if metadata.CreationTimestamp != nil {
		age = FormatAge(*metadata.CreationTimestamp)
	}
	if metadata.DeletionTimestamp != nil {
		return strings.TrimSpace(age + " (terminating)")
	}
	return age
}

// deletionBlockedReason returns why the controller is holding back a deletion, or "" if it is not.
func deletionBlockedReason(conditions *[]gen.Condition) string {
	if conditions == nil {
		return ""
	}
	for _, c := range *conditions {
		if c.Type != conditionFinalizing || c.Reason != reasonDeletionBlocked {
			continue
		}
		if c.Message == nil || *c.Message == "" {
			return "deletion is blocked"
		}
		return strings.TrimPrefix(*c.Message, deletionBlockedPrefix)
	}
	return ""
}
