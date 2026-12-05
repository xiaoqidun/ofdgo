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

package geom

import "math"

// polygonPoint 允许同结构的后端顶点直接参与裁剪，避免整片坐标转换
type polygonPoint interface {
	~struct{ X, Y float64 }
}

// ClipPolygon 按非退化凸窗口逐边裁剪多边形，保留原顶点绕向，不修改输入
// 入参: a 绘制顶点, b 已通过ConvexPolygon检查的裁剪顶点，均不含重复闭合点
// 返回: []P 交集顶点，少于三个顶点时不构成区域, bool 是否满足数值精度
func ClipPolygon[P polygonPoint](a, b []P) ([]P, bool) {
	if len(a) == 0 || len(b) == 0 {
		return nil, true
	}
	area := 0.0
	for i := range b {
		p0, p1 := Point(b[i]), Point(b[(i+1)%len(b)])
		area += p0.X*p1.Y - p1.X*p0.Y
	}
	windSign := 0.0
	if area > 0 {
		windSign = 1
	} else if area < 0 {
		windSign = -1
	}
	cur := a
	var buf1, buf2 []P
	useFirst := true
	for i, start := range b {
		origin, end := Point(start), Point(b[(i+1)%len(b)])
		dx, dy := end.X-origin.X, end.Y-origin.Y
		length := math.Hypot(dx, dy)
		if length == 0 {
			continue
		}
		dx, dy = dx/length, dy/length
		sign := windSign
		if sign == 0 {
			sign = 1.0
			for _, p := range b {
				if d := convexDistance(origin, Point(p), dx, dy); d != 0 {
					sign = math.Copysign(1, d)
					break
				}
			}
		}
		if len(cur) == 0 {
			break
		}
		var clipped []P
		if useFirst {
			if cap(buf1) < len(cur)+2 {
				buf1 = make([]P, 0, len(cur)+4)
			}
			clipped = buf1[:0]
		} else {
			if cap(buf2) < len(cur)+2 {
				buf2 = make([]P, 0, len(cur)+4)
			}
			clipped = buf2[:0]
		}
		previous := cur[len(cur)-1]
		previousDistance := sign * convexDistance(origin, Point(previous), dx, dy)
		if !finite(previousDistance) {
			return nil, false
		}
		for _, p := range cur {
			d := sign * convexDistance(origin, Point(p), dx, dy)
			if !finite(d) {
				return nil, false
			}
			if (d >= 0) != (previousDistance >= 0) {
				scale := math.Max(math.Abs(d), math.Abs(previousDistance))
				fraction := (previousDistance / scale) / (previousDistance/scale - d/scale)
				intersection := Lerp(Point(previous), Point(p), fraction)
				if dx == 0 {
					intersection.X = origin.X
				}
				if dy == 0 {
					intersection.Y = origin.Y
				}
				ip := P(intersection)
				if len(clipped) == 0 || ip != clipped[len(clipped)-1] {
					clipped = append(clipped, ip)
				}
			}
			if d >= 0 {
				if len(clipped) == 0 || p != clipped[len(clipped)-1] {
					clipped = append(clipped, p)
				}
			}
			previous, previousDistance = p, d
		}
		if len(clipped) > 1 && clipped[0] == clipped[len(clipped)-1] {
			clipped = clipped[:len(clipped)-1]
		}
		if useFirst {
			buf1 = clipped
		} else {
			buf2 = clipped
		}
		useFirst = !useFirst
		cur = clipped
	}
	return cur, true
}

// ConvexPolygon 检查所有顶点位于各边的同一侧且不自绕多圈，不修改输入
// 入参: points 不含重复闭合点的独立顶点
// 返回: []P 原顶点，非有限距离或异侧顶点返回nil, bool 是否为非退化凸多边形
func ConvexPolygon[P polygonPoint](points []P) ([]P, bool) {
	n := len(points)
	if n < 3 {
		return nil, false
	}
	sign := 0.0
	hasPrev := false
	var firstOrigin, prevOrigin Point
	var firstDX, firstDY, prevDX, prevDY float64
	firstSignX, prevSignX, flipsX := 0, 0, 0
	firstSignY, prevSignY, flipsY := 0, 0, 0
	checkTurn := func(o0 Point, dx0, dy0 float64, o1 Point, dx1, dy1 float64) bool {
		end1 := Point{X: o1.X + dx1, Y: o1.Y + dy1}
		d := convexDistance(o0, end1, dx0, dy0)
		if !finite(d) {
			return false
		}
		if d == 0 {
			return dx0*dx1+dy0*dy1 >= 0
		}
		if sign == 0 {
			sign = math.Copysign(1, d)
			return true
		}
		return sign*d >= 0
	}
	for i := range n {
		origin, end := Point(points[i]), Point(points[(i+1)%n])
		rawDX, rawDY := end.X-origin.X, end.Y-origin.Y
		length := math.Hypot(rawDX, rawDY)
		if !finite(length) {
			return nil, false
		}
		if length == 0 {
			continue
		}
		dx, dy := rawDX/length, rawDY/length
		if rawDX != 0 {
			sx := 1
			if rawDX < 0 {
				sx = -1
			}
			if firstSignX == 0 {
				firstSignX = sx
			} else if sx != prevSignX {
				flipsX++
				if flipsX > 2 {
					return nil, false
				}
			}
			prevSignX = sx
		}
		if rawDY != 0 {
			sy := 1
			if rawDY < 0 {
				sy = -1
			}
			if firstSignY == 0 {
				firstSignY = sy
			} else if sy != prevSignY {
				flipsY++
				if flipsY > 2 {
					return nil, false
				}
			}
			prevSignY = sy
		}
		if !hasPrev {
			firstOrigin, firstDX, firstDY = origin, dx, dy
			hasPrev = true
		} else if !checkTurn(prevOrigin, prevDX, prevDY, origin, dx, dy) {
			return nil, false
		}
		prevOrigin, prevDX, prevDY = origin, dx, dy
	}
	if !hasPrev || sign == 0 {
		return nil, false
	}
	if !checkTurn(prevOrigin, prevDX, prevDY, firstOrigin, firstDX, firstDY) {
		return nil, false
	}
	if firstSignX != 0 && prevSignX != firstSignX {
		flipsX++
	}
	if firstSignY != 0 && prevSignY != firstSignY {
		flipsY++
	}
	if flipsX > 2 || flipsY > 2 {
		return nil, false
	}
	return points, true
}

// convexDistance 按浮点乘法误差界识别共线点，不使用固定坐标容差
// 入参: start 边起点, point 待测顶点, dx 横向单位分量, dy 纵向单位分量
// 返回: float64 顶点到边的有向距离
func convexDistance(start, point Point, dx, dy float64) float64 {
	x, y := point.X-start.X, point.Y-start.Y
	distance := math.FMA(dx, y, -dy*x)
	errorBound := (math.Abs(dx*y) + math.Abs(dy*x)) * 0x1p-49
	if finite(errorBound) && math.Abs(distance) <= errorBound {
		return 0
	}
	return distance
}
