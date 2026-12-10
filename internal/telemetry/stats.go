package telemetry

import "math"

const (
	zAlpha = 1.959963984540054
	zPower = 0.8416212335729143
)

// WilsonCI returns the 95% Wilson score interval for a binomial proportion.
func WilsonCI(successes, total int) (low, high float64) {
	if total <= 0 {
		return 0, 0
	}
	n := float64(total)
	p := float64(successes) / n
	z2 := zAlpha * zAlpha
	denom := 1 + z2/n
	center := (p + z2/(2*n)) / denom
	half := zAlpha * math.Sqrt(p*(1-p)/n+z2/(4*n*n)) / denom
	return clamp01(center - half), clamp01(center + half)
}

// DiffProportionsCI returns p2-p1 and its Newcombe-Wilson 95% interval.
func DiffProportionsCI(s1, n1, s2, n2 int) (diff, low, high float64) {
	if n1 <= 0 || n2 <= 0 {
		return 0, 0, 0
	}
	p1 := float64(s1) / float64(n1)
	p2 := float64(s2) / float64(n2)
	l1, u1 := WilsonCI(s1, n1)
	l2, u2 := WilsonCI(s2, n2)
	diff = p2 - p1
	low = diff - math.Sqrt((p2-l2)*(p2-l2)+(u1-p1)*(u1-p1))
	high = diff + math.Sqrt((u2-p2)*(u2-p2)+(p1-l1)*(p1-l1))
	return diff, low, high
}

// SRMPValue is the chi-square goodness-of-fit p-value against an equal split.
func SRMPValue(counts []int) float64 {
	k := len(counts)
	if k < 2 {
		return 1.0
	}
	total := 0
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 1.0
	}
	exp := float64(total) / float64(k)
	chi2 := 0.0
	for _, c := range counts {
		d := float64(c) - exp
		chi2 += d * d / exp
	}
	if k == 2 {
		return math.Erfc(math.Sqrt(chi2 / 2))
	}
	return gammaQ(float64(k-1)/2, chi2/2)
}

// gammaQ is the regularized upper incomplete gamma function Q(a, x).
func gammaQ(a, x float64) float64 {
	if x <= 0 {
		return 1
	}
	lg, _ := math.Lgamma(a)
	if x < a+1 {
		sum, term := 1/a, 1/a
		for n := 1; n < 500; n++ {
			term *= x / (a + float64(n))
			sum += term
			if math.Abs(term) < math.Abs(sum)*1e-14 {
				break
			}
		}
		return clamp01(1 - sum*math.Exp(-x+a*math.Log(x)-lg))
	}
	b := x + 1 - a
	c := 1 / 1e-300
	d := 1 / b
	h := d
	for i := 1; i < 500; i++ {
		an := -float64(i) * (float64(i) - a)
		b += 2
		d = an*d + b
		if math.Abs(d) < 1e-300 {
			d = 1e-300
		}
		c = b + an/c
		if math.Abs(c) < 1e-300 {
			c = 1e-300
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < 1e-14 {
			break
		}
	}
	return clamp01(math.Exp(-x+a*math.Log(x)-lg) * h)
}

// MinDetectableEffect approximates the two-sided MDE (alpha=0.05, 80% power).
func MinDetectableEffect(pBase float64, nPerArm int) float64 {
	if nPerArm <= 0 {
		return 1.0
	}
	p := clamp01(pBase)
	return clamp01((zAlpha + zPower) * math.Sqrt(2*p*(1-p)/float64(nPerArm)))
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
