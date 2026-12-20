package com.afinn.mass.control

import android.view.Surface
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenEdgeHighlightTest {

    @Test
    fun sanitizedZeroesNegativeAndNonFiniteValues() {
        val radii = ScreenCornerRadii(
            topLeft = -10f,
            topRight = Float.NaN,
            bottomRight = Float.POSITIVE_INFINITY,
            bottomLeft = 48f
        ).sanitized()

        assertEquals(0f, radii.topLeft, 0.001f)
        assertEquals(0f, radii.topRight, 0.001f)
        assertEquals(0f, radii.bottomRight, 0.001f)
        assertEquals(48f, radii.bottomLeft, 0.001f)
    }

    @Test
    fun clampedForPreservesValidAsymmetricRadiiAndScalesOversizedCorners() {
        val normal = ScreenCornerRadii(120f, 120f, 84f, 84f).clampedFor(1080f, 2400f)
        assertEquals(ScreenCornerRadii(120f, 120f, 84f, 84f), normal)

        // Top edge sum = 1200 > width 1000 -> scale factor = 1000 / 1200 = 5/6
        val oversized = ScreenCornerRadii(600f, 600f, 300f, 300f).clampedFor(1000f, 2000f)
        assertEquals(500f, oversized.topLeft, 0.01f)
        assertEquals(500f, oversized.topRight, 0.01f)
        assertEquals(250f, oversized.bottomRight, 0.01f)
        assertEquals(250f, oversized.bottomLeft, 0.01f)

        assertEquals(ScreenCornerRadii.ZERO, normal.clampedFor(0f, 2400f))
        assertEquals(ScreenCornerRadii.ZERO, normal.clampedFor(1080f, -1f))
    }

    @Test
    fun insetByProducesConcentricRadiiWithoutNegatives() {
        val outer = ScreenCornerRadii(topLeft = 110f, topRight = 110f, bottomRight = 12f, bottomLeft = 0f)
        val inner = outer.insetBy(15f)

        assertEquals(95f, inner.topLeft, 0.001f)
        assertEquals(95f, inner.topRight, 0.001f)
        assertEquals(0f, inner.bottomRight, 0.001f)
        assertEquals(0f, inner.bottomLeft, 0.001f)
    }

    @Test
    fun needsOuterClipDetectsOnlyPositiveCornersSmallerThanInset() {
        assertFalse(ScreenCornerRadii.ZERO.needsOuterClipForInset(13.5f))
        assertFalse(ScreenCornerRadii(110f, 110f, 96f, 96f).needsOuterClipForInset(13.5f))
        assertFalse(ScreenCornerRadii(13.5f, 13.5f, 0f, 0f).needsOuterClipForInset(13.5f))
        assertTrue(ScreenCornerRadii(110f, 110f, 8f, 110f).needsOuterClipForInset(13.5f))
    }

    @Test
    fun toFloatArrayWritesPerCornerXYPairsInClockwiseOrder() {
        val radii = ScreenCornerRadii(10f, 20f, 30f, 40f)
        assertArrayEquals(
            floatArrayOf(10f, 10f, 20f, 20f, 30f, 30f, 40f, 40f),
            radii.toFloatArray(),
            0.001f
        )
    }

    @Test
    fun fromNaturalTopBottomMapsAllFourDisplayRotations() {
        val r0 = ScreenCornerRadiiResolver.fromNaturalTopBottom(
            topRadiusPx = 120f,
            bottomRadiusPx = 80f,
            defaultRadiusPx = 60f,
            surfaceRotation = Surface.ROTATION_0
        )
        assertEquals(ScreenCornerRadii(120f, 120f, 80f, 80f), r0)

        // 90° CCW -> natural top moves to left edge (TL, BL)
        val r90 = ScreenCornerRadiiResolver.fromNaturalTopBottom(
            topRadiusPx = 120f,
            bottomRadiusPx = 80f,
            defaultRadiusPx = 60f,
            surfaceRotation = Surface.ROTATION_90
        )
        assertEquals(ScreenCornerRadii(120f, 80f, 80f, 120f), r90)

        // 180° -> natural top moves to bottom edge (BR, BL)
        val r180 = ScreenCornerRadiiResolver.fromNaturalTopBottom(
            topRadiusPx = 120f,
            bottomRadiusPx = 80f,
            defaultRadiusPx = 60f,
            surfaceRotation = Surface.ROTATION_180
        )
        assertEquals(ScreenCornerRadii(80f, 80f, 120f, 120f), r180)

        // 270° (90° CW) -> natural top moves to right edge (TR, BR)
        val r270 = ScreenCornerRadiiResolver.fromNaturalTopBottom(
            topRadiusPx = 120f,
            bottomRadiusPx = 80f,
            defaultRadiusPx = 60f,
            surfaceRotation = Surface.ROTATION_270
        )
        assertEquals(ScreenCornerRadii(80f, 120f, 120f, 80f), r270)

        // Missing top/bottom dimens fall back to defaultRadiusPx.
        val defaultFallback = ScreenCornerRadiiResolver.fromNaturalTopBottom(
            topRadiusPx = 0f,
            bottomRadiusPx = 0f,
            defaultRadiusPx = 96f,
            surfaceRotation = Surface.ROTATION_0
        )
        assertEquals(ScreenCornerRadii(96f, 96f, 96f, 96f), defaultFallback)
    }

    @Test
    fun selectBestPrioritizesWindowInsetsMergesDisplayAndFallsBackToResources() {
        // WindowInsets wins per corner, Display fills corners not yet reported by insets.
        val merged = ScreenCornerRadiiResolver.selectBest(
            windowInsetsRadii = ScreenCornerRadii(118f, 118f, 0f, 0f),
            displayRadii = ScreenCornerRadii(110f, 110f, 92f, 92f),
            resourceRadii = ScreenCornerRadii(64f, 64f, 64f, 64f)
        )
        assertEquals(ScreenCornerRadii(118f, 118f, 92f, 92f), merged)

        // API < 31 (or API 31+ all zeros) falls back to framework dimen resources.
        val fallback = ScreenCornerRadiiResolver.selectBest(
            windowInsetsRadii = ScreenCornerRadii.ZERO,
            displayRadii = ScreenCornerRadii.ZERO,
            resourceRadii = ScreenCornerRadii(88f, 88f, 72f, 72f)
        )
        assertEquals(ScreenCornerRadii(88f, 88f, 72f, 72f), fallback)

        // Square screen with all zeros stays ZERO.
        val square = ScreenCornerRadiiResolver.selectBest(
            windowInsetsRadii = null,
            displayRadii = ScreenCornerRadii.ZERO,
            resourceRadii = ScreenCornerRadii.ZERO
        )
        assertEquals(ScreenCornerRadii.ZERO, square)
    }

    @Test
    fun edgeHighlightLayerPlanBuildsOuterToInnerGlowAndCrispBorder() {
        val multi = EdgeHighlightLayerPlan.build(borderWidthPx = 7.5f, glowWidthPx = 27f)
        assertEquals(3, multi.size)
        assertTrue(multi[0].widthPx > multi[1].widthPx && multi[1].widthPx > multi[2].widthPx)
        assertEquals(27f, multi[0].widthPx, 0.001f)
        assertEquals(7.5f, multi[2].widthPx, 0.001f)
        assertEquals(1f, multi[2].alphaFactor, 0.001f)

        val single = EdgeHighlightLayerPlan.build(borderWidthPx = 6f, glowWidthPx = 6f)
        assertEquals(1, single.size)
        assertEquals(6f, single[0].widthPx, 0.001f)

        assertTrue(EdgeHighlightLayerPlan.build(borderWidthPx = 0f, glowWidthPx = 20f).isEmpty())
    }

    @Test
    fun marqueePhaseNormalizesIntoHalfOpenFullTurn() {
        assertEquals(0f, MarqueeShaderMath.normalizePhaseDegrees(0f), 0.001f)
        assertEquals(0f, MarqueeShaderMath.normalizePhaseDegrees(360f), 0.001f)
        assertEquals(45f, MarqueeShaderMath.normalizePhaseDegrees(405f), 0.001f)
        assertEquals(330f, MarqueeShaderMath.normalizePhaseDegrees(-30f), 0.001f)
        assertEquals(0f, MarqueeShaderMath.normalizePhaseDegrees(Float.NaN), 0.001f)
        assertEquals(0f, MarqueeShaderMath.normalizePhaseDegrees(Float.POSITIVE_INFINITY), 0.001f)
    }

    @Test
    fun marqueeAspectScaleMatchesPortraitLandscapeAndSquareScreens() {
        val (px, py) = MarqueeShaderMath.aspectScale(1080f, 2400f)
        assertEquals(1f, px, 0.001f)
        assertEquals(2400f / 1080f, py, 0.001f)

        val (lx, ly) = MarqueeShaderMath.aspectScale(2400f, 1080f)
        assertEquals(2400f / 1080f, lx, 0.001f)
        assertEquals(1f, ly, 0.001f)

        assertEquals(1f to 1f, MarqueeShaderMath.aspectScale(1000f, 1000f))
        assertEquals(1f to 1f, MarqueeShaderMath.aspectScale(0f, 1000f))
    }

    @Test
    fun marqueePalettesWrapSeamlesslyAtZeroAndOne() {
        listOf(ScreenEdgeHighlightPalette.ACTIVE, ScreenEdgeHighlightPalette.TAKEOVER).forEach { palette ->
            assertEquals(palette.colors.size, palette.positions.size)
            assertTrue(palette.colors.size >= 2)
            assertEquals(0f, palette.positions.first(), 0.0001f)
            assertEquals(1f, palette.positions.last(), 0.0001f)
            assertEquals(palette.colors.first(), palette.colors.last())
            for (i in 1 until palette.positions.size) {
                assertTrue(palette.positions[i] > palette.positions[i - 1])
            }
        }
        assertFalse(ScreenEdgeHighlightPalette.ACTIVE == ScreenEdgeHighlightPalette.TAKEOVER)
    }
}
