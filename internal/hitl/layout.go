package hitl

import (
	"math"
	"sort"
	"strings"
)

// LayoutNode holds computed 2D geometry for a GraphNode.
type LayoutNode struct {
	Node GraphNode
	X    float32
	Y    float32
	W    float32
	H    float32
	Rank int
}

// LayoutEdge holds computed cubic Bézier geometry for a GraphEdge.
type LayoutEdge struct {
	Edge           GraphEdge
	X0, Y0         float32
	CX1, CY1       float32
	CX2, CY2       float32
	X1, Y1         float32
	LabelX, LabelY float32
	IsBackEdge     bool
}

// GraphLayout is the deterministic auto-computed 2D layout for a GraphSpec.
type GraphLayout struct {
	Nodes  []LayoutNode
	Edges  []LayoutEdge
	Width  float32
	Height float32
}

// ComputeGraphLayout runs a deterministic Sugiyama-style layered DAG layout
// (handling cycles via back-edge reversal and minimizing crossings via
// barycenter sweeps) so agents never hand-calculate diagram coordinates.
func ComputeGraphLayout(spec *GraphSpec) GraphLayout {
	if spec == nil || len(spec.Nodes) == 0 {
		return GraphLayout{}
	}

	const (
		nodeW    float32 = 176
		nodeH    float32 = 54
		rankGap  float32 = 72
		crossGap float32 = 34
		pad      float32 = 28
	)

	lr := strings.EqualFold(spec.Direction, "LR")

	idxByID := make(map[string]int, len(spec.Nodes))
	for i, n := range spec.Nodes {
		if _, exists := idxByID[n.ID]; !exists {
			idxByID[n.ID] = i
		}
	}

	// Filter valid edges and break cycles via DFS back-edge detection.
	adj := make([][]int, len(spec.Nodes))
	type edgeRec struct {
		edge   GraphEdge
		u, v   int
		isBack bool
	}
	var edges []edgeRec
	for _, e := range spec.Edges {
		u, okU := idxByID[e.From]
		v, okV := idxByID[e.To]
		if !okU || !okV {
			continue
		}
		edges = append(edges, edgeRec{edge: e, u: u, v: v})
		adj[u] = append(adj[u], len(edges)-1)
	}

	color := make([]int, len(spec.Nodes)) // 0=unvisited, 1=visiting, 2=done
	var dfs func(u int)
	dfs = func(u int) {
		color[u] = 1
		for _, ei := range adj[u] {
			v := edges[ei].v
			if u == v || color[v] == 1 {
				edges[ei].isBack = true
				continue
			}
			if color[v] == 0 {
				dfs(v)
			}
		}
		color[u] = 2
	}
	for i := range spec.Nodes {
		if color[i] == 0 {
			dfs(i)
		}
	}

	// Compute longest-path ranks on the acyclic forward edges.
	fwdIn := make([][]int, len(spec.Nodes))
	fwdOut := make([][]int, len(spec.Nodes))
	indeg := make([]int, len(spec.Nodes))
	for _, er := range edges {
		if er.isBack {
			continue
		}
		fwdOut[er.u] = append(fwdOut[er.u], er.v)
		fwdIn[er.v] = append(fwdIn[er.v], er.u)
		indeg[er.v]++
	}

	rank := make([]int, len(spec.Nodes))
	queue := make([]int, 0, len(spec.Nodes))
	for i, d := range indeg {
		if d == 0 {
			queue = append(queue, i)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		for _, v := range fwdOut[u] {
			if rank[u]+1 > rank[v] {
				rank[v] = rank[u] + 1
			}
			indeg[v]--
			if indeg[v] == 0 {
				queue = append(queue, v)
			}
		}
	}

	maxRank := 0
	for _, r := range rank {
		if r > maxRank {
			maxRank = r
		}
	}

	layers := make([][]int, maxRank+1)
	for i, r := range rank {
		layers[r] = append(layers[r], i)
	}

	// Two barycenter sweeps (top-down and bottom-up) to reduce edge crossings.
	posInLayer := make([]int, len(spec.Nodes))
	updatePositions := func() {
		for _, layer := range layers {
			for pos, id := range layer {
				posInLayer[id] = pos
			}
		}
	}
	updatePositions()

	for sweep := 0; sweep < 2; sweep++ {
		for r := 1; r <= maxRank; r++ {
			bary := make(map[int]float64, len(layers[r]))
			for _, u := range layers[r] {
				if len(fwdIn[u]) == 0 {
					bary[u] = float64(posInLayer[u])
					continue
				}
				sum := 0.0
				for _, p := range fwdIn[u] {
					sum += float64(posInLayer[p])
				}
				bary[u] = sum / float64(len(fwdIn[u]))
			}
			sort.SliceStable(layers[r], func(i, j int) bool {
				return bary[layers[r][i]] < bary[layers[r][j]]
			})
			updatePositions()
		}
		for r := maxRank - 1; r >= 0; r-- {
			bary := make(map[int]float64, len(layers[r]))
			for _, u := range layers[r] {
				if len(fwdOut[u]) == 0 {
					bary[u] = float64(posInLayer[u])
					continue
				}
				sum := 0.0
				for _, c := range fwdOut[u] {
					sum += float64(posInLayer[c])
				}
				bary[u] = sum / float64(len(fwdOut[u]))
			}
			sort.SliceStable(layers[r], func(i, j int) bool {
				return bary[layers[r][i]] < bary[layers[r][j]]
			})
			updatePositions()
		}
	}

	// Compute centered cross-axis coordinates for each layer.
	maxLayerSize := 1
	for _, layer := range layers {
		if len(layer) > maxLayerSize {
			maxLayerSize = len(layer)
		}
	}

	var totalCross float32
	if lr {
		totalCross = float32(maxLayerSize)*nodeH + float32(maxLayerSize-1)*crossGap
	} else {
		totalCross = float32(maxLayerSize)*nodeW + float32(maxLayerSize-1)*crossGap
	}

	nodesOut := make([]LayoutNode, len(spec.Nodes))
	var maxX, maxY float32
	for r, layer := range layers {
		var layerCross float32
		if lr {
			layerCross = float32(len(layer))*nodeH + float32(len(layer)-1)*crossGap
		} else {
			layerCross = float32(len(layer))*nodeW + float32(len(layer)-1)*crossGap
		}
		offset := (totalCross - layerCross) / 2
		for idx, id := range layer {
			var x, y float32
			if lr {
				x = pad + float32(r)*(nodeW+rankGap)
				y = pad + offset + float32(idx)*(nodeH+crossGap)
			} else {
				x = pad + offset + float32(idx)*(nodeW+crossGap)
				y = pad + float32(r)*(nodeH+rankGap)
			}
			nodesOut[id] = LayoutNode{
				Node: spec.Nodes[id],
				X:    x,
				Y:    y,
				W:    nodeW,
				H:    nodeH,
				Rank: r,
			}
			if x+nodeW+pad > maxX {
				maxX = x + nodeW + pad
			}
			if y+nodeH+pad > maxY {
				maxY = y + nodeH + pad
			}
		}
	}

	// Build smooth cubic Bézier edges.
	edgesOut := make([]LayoutEdge, 0, len(edges))
	for _, er := range edges {
		a := nodesOut[er.u]
		b := nodesOut[er.v]
		le := LayoutEdge{
			Edge:       er.edge,
			IsBackEdge: er.isBack,
		}
		if er.u == er.v {
			// Self-loop on right side of node.
			le.X0 = a.X + a.W
			le.Y0 = a.Y + a.H*0.3
			le.X1 = a.X + a.W
			le.Y1 = a.Y + a.H*0.75
			le.CX1 = a.X + a.W + 46
			le.CY1 = a.Y - 12
			le.CX2 = a.X + a.W + 46
			le.CY2 = a.Y + a.H + 12
			le.LabelX = a.X + a.W + 38
			le.LabelY = a.Y + a.H/2
			if le.LabelX+pad > maxX {
				maxX = le.LabelX + pad
			}
		} else if lr {
			if !er.isBack {
				le.X0 = a.X + a.W
				le.Y0 = a.Y + a.H/2
				le.X1 = b.X
				le.Y1 = b.Y + b.H/2
				dx := float32(math.Max(30, float64(le.X1-le.X0)*0.45))
				le.CX1, le.CY1 = le.X0+dx, le.Y0
				le.CX2, le.CY2 = le.X1-dx, le.Y1
				le.LabelX = (le.X0 + le.X1) / 2
				le.LabelY = (le.Y0+le.Y1)/2 - 8
			} else {
				// Curve back-edges gently underneath.
				le.X0 = a.X + a.W/2
				le.Y0 = a.Y + a.H
				le.X1 = b.X + b.W/2
				le.Y1 = b.Y + b.H
				arcY := maxY - pad/2
				le.CX1, le.CY1 = le.X0, arcY+28
				le.CX2, le.CY2 = le.X1, arcY+28
				le.LabelX = (le.X0 + le.X1) / 2
				le.LabelY = arcY + 14
				if arcY+36 > maxY {
					maxY = arcY + 36
				}
			}
		} else {
			if !er.isBack {
				le.X0 = a.X + a.W/2
				le.Y0 = a.Y + a.H
				le.X1 = b.X + b.W/2
				le.Y1 = b.Y
				dy := float32(math.Max(28, float64(le.Y1-le.Y0)*0.45))
				le.CX1, le.CY1 = le.X0, le.Y0+dy
				le.CX2, le.CY2 = le.X1, le.Y1-dy
				le.LabelX = (le.X0 + le.X1) / 2
				le.LabelY = (le.Y0 + le.Y1) / 2
			} else {
				// Curve back-edges gently along the right margin.
				le.X0 = a.X + a.W
				le.Y0 = a.Y + a.H/2
				le.X1 = b.X + b.W
				le.Y1 = b.Y + b.H/2
				arcX := maxX - pad/2
				le.CX1, le.CY1 = arcX+36, le.Y0
				le.CX2, le.CY2 = arcX+36, le.Y1
				le.LabelX = arcX + 24
				le.LabelY = (le.Y0 + le.Y1) / 2
				if arcX+48 > maxX {
					maxX = arcX + 48
				}
			}
		}
		edgesOut = append(edgesOut, le)
	}

	return GraphLayout{
		Nodes:  nodesOut,
		Edges:  edgesOut,
		Width:  maxX,
		Height: maxY,
	}
}
