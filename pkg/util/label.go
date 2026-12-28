/*
Copyright 2022 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"fmt"
	"net"
	"strings"

	"k8s.io/apimachinery/pkg/api/validate/content"
)

// SanitizeHostInfoLabel ensures that the ESXi host information passed as a parameter confirms to
// the label value constraints documented at
// https://k8s.io/docs/concepts/overview/working-with-objects/labels/#syntax-and-character-set
//
// The expected inputs for the object are IP addresses or FQDNs of the ESXi hosts.
func SanitizeHostInfoLabel(info string) string {
	updatedInfo := stripZoneInfo(info)
	ip := net.ParseIP(updatedInfo)
	if ip != nil {
		if ipv4 := ip.To4(); ipv4 == nil {
			// In case of an IPv6 address, replace `:` with the acceptable `-` character.
			// The size for the string would never exceed 52 (8 * 4 (address) + 7 (dashes) + 13 (suffix) = 52) characters.
			return fmt.Sprintf("%s.ipv6-literal", strings.ReplaceAll(updatedInfo, ":", "-"))
		}
		return updatedInfo
	}
	return truncateLabelLength(info)
}

// stripZoneInfo removes the zone info from an IPv6 address.
// This might not be exactly relevant since zone is used for link-local addresses and
// would not be meaningful outside the host.
// TODO (srm09): consider removing it in the future.
func stripZoneInfo(info string) string {
	before, _, ok := strings.CutLast(info, "%")
	if !ok {
		return info
	}
	return before
}

func truncateLabelLength(inputURL string) string {
	if len(inputURL) <= content.LabelValueMaxLength {
		return inputURL
	}

	for {
		pos := strings.LastIndex(inputURL, ".")
		if pos == -1 {
			return inputURL[:content.LabelValueMaxLength]
		}
		inputURL = inputURL[0:pos]
		if len(inputURL) <= content.LabelValueMaxLength {
			break
		}
	}
	return inputURL
}
