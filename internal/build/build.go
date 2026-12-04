// Copyright 2025-2026 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package build

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// Version 构建时注入的应用版本号
var Version string

// DisplayVersion 返回按北京时区格式化的构建版本号
// 返回: string 格式化后的版本号
func DisplayVersion() string {
	value := strings.TrimSpace(Version)
	if value == "" || strings.EqualFold(value, "develop") {
		return "develop"
	}
	left, right, ok := strings.Cut(value, "-")
	if !ok || (len(right) != 40 && len(right) != 64) {
		return value
	}
	seconds, err := strconv.ParseInt(left, 10, 64)
	if err != nil || seconds <= 0 {
		return value
	}
	if _, err := hex.DecodeString(right); err != nil {
		return value
	}
	return time.Unix(seconds, 0).In(time.FixedZone("CST", 8*3600)).Format("20060102") + "-" + right[:7]
}
