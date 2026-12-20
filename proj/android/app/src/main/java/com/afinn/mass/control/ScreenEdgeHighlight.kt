package com.afinn.mass.control

import android.animation.ValueAnimator
import android.content.Context
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.ColorFilter
import android.graphics.Matrix
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.Rect
import android.graphics.RectF
import android.graphics.SweepGradient
import android.graphics.drawable.Animatable
import android.graphics.drawable.Drawable
import android.hardware.display.DisplayManager
import android.os.Build
import android.view.Display
import android.view.RoundedCorner
import android.view.Surface
import android.view.View
import android.view.WindowInsets
import android.view.WindowManager
import android.view.animation.LinearInterpolator
import kotlin.math.min
import kotlin.math.roundToInt

/**
 * Per-corner physical screen radii (in pixels) for the four display corners in the
 * current window orientation.
 */
data class ScreenCornerRadii(
    val topLeft: Float = 0f,
    val topRight: Float = 0f,
    val bottomRight: Float = 0f,
    val bottomLeft: Float = 0f
) {
    fun hasAnyRoundedCorner(): Boolean =
        topLeft > 0f || topRight > 0f || bottomRight > 0f || bottomLeft > 0f

    fun sanitized(): ScreenCornerRadii = ScreenCornerRadii(
        topLeft = sanitizeRadius(topLeft),
        topRight = sanitizeRadius(topRight),
        bottomRight = sanitizeRadius(bottomRight),
        bottomLeft = sanitizeRadius(bottomLeft)
    )

    /**
     * Clamps corner radii proportionally (matching CSS / Skia border-radius clamping)
     * so adjacent corners along any edge never overlap for the given [width] and [height].
     */
    fun clampedFor(width: Float, height: Float): ScreenCornerRadii {
        if (!width.isFinite() || !height.isFinite() || width <= 0f || height <= 0f) {
            return ZERO
        }
        val tl = sanitizeRadius(topLeft)
        val tr = sanitizeRadius(topRight)
        val br = sanitizeRadius(bottomRight)
        val bl = sanitizeRadius(bottomLeft)

        var scale = 1f
        if (tl + tr > 0f) scale = min(scale, width / (tl + tr))
        if (bl + br > 0f) scale = min(scale, width / (bl + br))
        if (tl + bl > 0f) scale = min(scale, height / (tl + bl))
        if (tr + br > 0f) scale = min(scale, height / (tr + br))

        return if (scale >= 1f) {
            ScreenCornerRadii(tl, tr, br, bl)
        } else {
            ScreenCornerRadii(tl * scale, tr * scale, br * scale, bl * scale)
        }
    }

    /**
     * Computes concentric inner corner radii for a stroke or frame inset inward by [insetPx].
     */
    fun insetBy(insetPx: Float): ScreenCornerRadii {
        val delta = sanitizeRadius(insetPx)
        return ScreenCornerRadii(
            topLeft = (sanitizeRadius(topLeft) - delta).coerceAtLeast(0f),
            topRight = (sanitizeRadius(topRight) - delta).coerceAtLeast(0f),
            bottomRight = (sanitizeRadius(bottomRight) - delta).coerceAtLeast(0f),
            bottomLeft = (sanitizeRadius(bottomLeft) - delta).coerceAtLeast(0f)
        )
    }

    /**
     * Fills any zero corner in this instance from [fallback] while preserving positive corners.
     */
    fun mergeFallback(fallback: ScreenCornerRadii): ScreenCornerRadii {
        val primary = sanitized()
        val fb = fallback.sanitized()
        return ScreenCornerRadii(
            topLeft = if (primary.topLeft > 0f) primary.topLeft else fb.topLeft,
            topRight = if (primary.topRight > 0f) primary.topRight else fb.topRight,
            bottomRight = if (primary.bottomRight > 0f) primary.bottomRight else fb.bottomRight,
            bottomLeft = if (primary.bottomLeft > 0f) primary.bottomLeft else fb.bottomLeft
        )
    }

    /**
     * True when any rounded corner has a positive radius smaller than [insetPx], meaning a
     * mitered concentric inner stroke would protrude unless clipped to the outer rounded rect.
     */
    fun needsOuterClipForInset(insetPx: Float): Boolean {
        val delta = sanitizeRadius(insetPx)
        if (delta <= 0f) return false
        return (topLeft > 0f && topLeft < delta) ||
            (topRight > 0f && topRight < delta) ||
            (bottomRight > 0f && bottomRight < delta) ||
            (bottomLeft > 0f && bottomLeft < delta)
    }

    fun writeTo(out: FloatArray) {
        out[0] = topLeft
        out[1] = topLeft
        out[2] = topRight
        out[3] = topRight
        out[4] = bottomRight
        out[5] = bottomRight
        out[6] = bottomLeft
        out[7] = bottomLeft
    }

    fun toFloatArray(): FloatArray = FloatArray(8).also { writeTo(it) }

    companion object {
        val ZERO = ScreenCornerRadii()

        private fun sanitizeRadius(value: Float): Float =
            if (value.isFinite() && value > 0f) value else 0f
    }
}

/**
 * Resolves the physical display's per-corner rounded radii across Android API levels
 * and screen rotations.
 *
 * Resolution priority:
 * 1. API 31+ [WindowInsets.getRoundedCorner] (merged per-corner with [Display.getRoundedCorner]
 *    so early pre-layout passes still pick up all four physical display corners).
 * 2. System framework dimen resources (`rounded_corner_radius_top`,
 *    `rounded_corner_radius_bottom`, `rounded_corner_radius`) rotated to match the active
 *    display orientation on API < 31 or devices whose API 31+ HAL reports all zeros.
 * 3. [ScreenCornerRadii.ZERO] for genuinely square displays.
 */
object ScreenCornerRadiiResolver {

    internal fun fromNaturalTopBottom(
        topRadiusPx: Float,
        bottomRadiusPx: Float,
        defaultRadiusPx: Float,
        surfaceRotation: Int
    ): ScreenCornerRadii {
        val fallback = if (defaultRadiusPx.isFinite() && defaultRadiusPx > 0f) defaultRadiusPx else 0f
        val top = if (topRadiusPx.isFinite() && topRadiusPx > 0f) topRadiusPx else fallback
        val bottom = if (bottomRadiusPx.isFinite() && bottomRadiusPx > 0f) bottomRadiusPx else fallback
        return when (surfaceRotation) {
            // Device rotated 90° CCW: natural top sits on the left edge (TL, BL).
            Surface.ROTATION_90 -> ScreenCornerRadii(
                topLeft = top,
                topRight = bottom,
                bottomRight = bottom,
                bottomLeft = top
            )
            // Device rotated 180°: natural top sits on the bottom edge (BL, BR).
            Surface.ROTATION_180 -> ScreenCornerRadii(
                topLeft = bottom,
                topRight = bottom,
                bottomRight = top,
                bottomLeft = top
            )
            // Device rotated 90° CW: natural top sits on the right edge (TR, BR).
            Surface.ROTATION_270 -> ScreenCornerRadii(
                topLeft = bottom,
                topRight = top,
                bottomRight = top,
                bottomLeft = bottom
            )
            else -> ScreenCornerRadii(
                topLeft = top,
                topRight = top,
                bottomRight = bottom,
                bottomLeft = bottom
            )
        }
    }

    internal fun selectBest(
        windowInsetsRadii: ScreenCornerRadii?,
        displayRadii: ScreenCornerRadii?,
        resourceRadii: ScreenCornerRadii?
    ): ScreenCornerRadii {
        val mergedApiRadii = when {
            windowInsetsRadii != null && displayRadii != null ->
                windowInsetsRadii.mergeFallback(displayRadii)
            windowInsetsRadii != null -> windowInsetsRadii.sanitized()
            displayRadii != null -> displayRadii.sanitized()
            else -> ScreenCornerRadii.ZERO
        }
        if (mergedApiRadii.hasAnyRoundedCorner()) {
            return mergedApiRadii
        }
        return (resourceRadii ?: ScreenCornerRadii.ZERO).sanitized()
    }

    fun resolve(
        context: Context,
        windowManager: WindowManager,
        windowInsets: WindowInsets? = null,
        view: View? = null
    ): ScreenCornerRadii {
        val display = resolveDisplay(context, windowManager, view)
        var insetsRadii: ScreenCornerRadii? = null
        var displayRadii: ScreenCornerRadii? = null

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            val effectiveInsets = windowInsets
                ?: view?.rootWindowInsets
                ?: runCatching { windowManager.currentWindowMetrics.windowInsets }.getOrNull()
            if (effectiveInsets != null) {
                insetsRadii = readFromWindowInsetsApi31(effectiveInsets)
            }
            if (display != null) {
                displayRadii = readFromDisplayApi31(display)
            }
        }

        val allowDefaultDisplayResources =
            display == null || display.displayId == Display.DEFAULT_DISPLAY
        val resourceRadii = if (allowDefaultDisplayResources) {
            val defaultRadius = readSystemDimenPx(context, "rounded_corner_radius")
            val topRadius = readSystemDimenPx(context, "rounded_corner_radius_top")
            val bottomRadius = readSystemDimenPx(context, "rounded_corner_radius_bottom")
            val rotation = runCatching { display?.rotation ?: Surface.ROTATION_0 }
                .getOrDefault(Surface.ROTATION_0)
            fromNaturalTopBottom(
                topRadiusPx = topRadius,
                bottomRadiusPx = bottomRadius,
                defaultRadiusPx = defaultRadius,
                surfaceRotation = rotation
            )
        } else {
            null
        }

        return selectBest(
            windowInsetsRadii = insetsRadii,
            displayRadii = displayRadii,
            resourceRadii = resourceRadii
        )
    }

    private fun resolveDisplay(
        context: Context,
        windowManager: WindowManager,
        view: View?
    ): Display? {
        view?.display?.let { return it }
        val dm = context.getSystemService(Context.DISPLAY_SERVICE) as? DisplayManager
        dm?.getDisplay(Display.DEFAULT_DISPLAY)?.let { return it }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            runCatching { context.display }.getOrNull()?.let { return it }
        }
        @Suppress("DEPRECATION")
        return runCatching { windowManager.defaultDisplay }.getOrNull()
    }

    private fun readFromWindowInsetsApi31(insets: WindowInsets): ScreenCornerRadii {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return ScreenCornerRadii.ZERO
        return ScreenCornerRadii(
            topLeft = insets.getRoundedCorner(RoundedCorner.POSITION_TOP_LEFT)?.radius?.toFloat() ?: 0f,
            topRight = insets.getRoundedCorner(RoundedCorner.POSITION_TOP_RIGHT)?.radius?.toFloat() ?: 0f,
            bottomRight = insets.getRoundedCorner(RoundedCorner.POSITION_BOTTOM_RIGHT)?.radius?.toFloat() ?: 0f,
            bottomLeft = insets.getRoundedCorner(RoundedCorner.POSITION_BOTTOM_LEFT)?.radius?.toFloat() ?: 0f
        )
    }

    private fun readFromDisplayApi31(display: Display): ScreenCornerRadii {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return ScreenCornerRadii.ZERO
        return ScreenCornerRadii(
            topLeft = display.getRoundedCorner(RoundedCorner.POSITION_TOP_LEFT)?.radius?.toFloat() ?: 0f,
            topRight = display.getRoundedCorner(RoundedCorner.POSITION_TOP_RIGHT)?.radius?.toFloat() ?: 0f,
            bottomRight = display.getRoundedCorner(RoundedCorner.POSITION_BOTTOM_RIGHT)?.radius?.toFloat() ?: 0f,
            bottomLeft = display.getRoundedCorner(RoundedCorner.POSITION_BOTTOM_LEFT)?.radius?.toFloat() ?: 0f
        )
    }

    private fun readSystemDimenPx(context: Context, name: String): Float {
        val res = context.resources
        val id = res.getIdentifier(name, "dimen", "android")
        if (id == 0) return 0f
        return runCatching { res.getDimension(id) }.getOrDefault(0f).coerceAtLeast(0f)
    }
}

internal data class EdgeHighlightLayer(
    val widthPx: Float,
    val alphaFactor: Float
)

internal object EdgeHighlightLayerPlan {
    fun build(borderWidthPx: Float, glowWidthPx: Float): List<EdgeHighlightLayer> {
        val border = if (borderWidthPx.isFinite() && borderWidthPx > 0f) borderWidthPx else 0f
        if (border <= 0f) return emptyList()
        val glow = if (glowWidthPx.isFinite() && glowWidthPx > border) glowWidthPx else border
        if (glow <= border) {
            return listOf(EdgeHighlightLayer(widthPx = border, alphaFactor = 1f))
        }
        val midWidth = border + (glow - border) * 0.42f
        return listOf(
            EdgeHighlightLayer(widthPx = glow, alphaFactor = 0.22f),
            EdgeHighlightLayer(widthPx = midWidth, alphaFactor = 0.42f),
            EdgeHighlightLayer(widthPx = border, alphaFactor = 1f)
        )
    }
}

/**
 * Seamless 360° color stop definition for the flowing edge marquee [SweepGradient].
 * First and last colors match at 0f and 1f so rotation wraps with zero seam.
 */
class ScreenEdgeHighlightPalette(
    val colors: IntArray,
    val positions: FloatArray
) {
    init {
        require(colors.size >= 2 && colors.size == positions.size) {
            "Palette requires >= 2 matching colors and positions"
        }
    }

    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is ScreenEdgeHighlightPalette) return false
        return colors.contentEquals(other.colors) && positions.contentEquals(other.positions)
    }

    override fun hashCode(): Int = 31 * colors.contentHashCode() + positions.contentHashCode()

    companion object {
        // Two opposite luminous crests (0.25 and 0.75) flowing clockwise over a subtle continuous rim.
        private val DUAL_CREST_POSITIONS = floatArrayOf(
            0.00f, 0.14f, 0.25f, 0.36f, 0.50f, 0.64f, 0.75f, 0.86f, 1.00f
        )

        /** Active AI control palette (purple / fuchsia / lavender flowing marquee). */
        val ACTIVE = ScreenEdgeHighlightPalette(
            colors = intArrayOf(
                0x307C3AED,
                0x8C9333EA.toInt(),
                0xE6E879F9.toInt(),
                0x8CA855F7.toInt(),
                0x306366F1,
                0x8C8B5CF6.toInt(),
                0xDEC084FC.toInt(),
                0x8C9333EA.toInt(),
                0x307C3AED
            ),
            positions = DUAL_CREST_POSITIONS
        )

        /** Manual takeover palette (sky-blue / cyan / ice-blue flowing marquee). */
        val TAKEOVER = ScreenEdgeHighlightPalette(
            colors = intArrayOf(
                0x300284C7,
                0x8C38BDF8.toInt(),
                0xE6BAE6FD.toInt(),
                0x8C22D3EE.toInt(),
                0x300EA5E9,
                0x8C38BDF8.toInt(),
                0xDE7DD3FC.toInt(),
                0x8C0EA5E9.toInt(),
                0x300284C7
            ),
            positions = DUAL_CREST_POSITIONS
        )
    }
}

internal object MarqueeShaderMath {
    const val DEFAULT_CYCLE_DURATION_MS = 3_600L

    fun normalizePhaseDegrees(degrees: Float): Float {
        if (!degrees.isFinite()) return 0f
        val wrapped = ((degrees % 360f) + 360f) % 360f
        return if (wrapped == 0f || wrapped >= 360f) 0f else wrapped
    }

    /**
     * Aspect-ratio scale factors mapping a unit sweep circle onto the screen's aspect ratio
     * so marquee highlights keep consistent relative length and angular pace on both
     * short and long edges in portrait or landscape.
     */
    fun aspectScale(width: Float, height: Float): Pair<Float, Float> {
        if (!width.isFinite() || !height.isFinite() || width <= 0f || height <= 0f) {
            return 1f to 1f
        }
        val minSide = min(width, height)
        return (width / minSide) to (height / minSide)
    }
}

/**
 * Full-screen edge highlight [Drawable] whose outer perimeter and concentric inner glow
 * follow the display's exact per-corner rounded radii ([ScreenCornerRadii]), animated with
 * a smooth GPU-accelerated flowing marquee sweep along all four edges and rounded corners.
 */
class ScreenEdgeHighlightDrawable(
    private val fillColor: Int,
    initialPalette: ScreenEdgeHighlightPalette = ScreenEdgeHighlightPalette.ACTIVE,
    borderWidthPx: Float,
    glowWidthPx: Float,
    initialCornerRadii: ScreenCornerRadii = ScreenCornerRadii.ZERO,
    private val cycleDurationMs: Long = MarqueeShaderMath.DEFAULT_CYCLE_DURATION_MS
) : Drawable(), Animatable {

    private var palette: ScreenEdgeHighlightPalette = initialPalette
    private var cornerRadii: ScreenCornerRadii = initialCornerRadii.sanitized()
    private var drawableAlpha: Int = 255
    private var phaseDegrees: Float = 0f
    private val layers: List<EdgeHighlightLayer> = EdgeHighlightLayerPlan.build(borderWidthPx, glowWidthPx)
    private val maxLayerHalfWidthPx: Float = (layers.maxOfOrNull { it.widthPx } ?: 0f) * 0.5f

    private val fillPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.FILL
    }
    private val strokePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeJoin = Paint.Join.MITER
        strokeMiter = 4f
    }

    private var sweepShader: SweepGradient = buildShader(palette)
    private val shaderMatrix = Matrix()

    private val outerRect = RectF()
    private val strokeRect = RectF()
    private val outerPath = Path()
    private val layerPaths = List(layers.size) { Path() }
    private val layerEffectiveWidths = FloatArray(layers.size)
    private val layerUseFillFallback = BooleanArray(layers.size)
    private val radiiScratch = FloatArray(8)
    private var geometryDirty = true
    private var needsOuterClip = false
    private var cachedWidth = 0f
    private var cachedHeight = 0f
    private var cachedLeft = 0f
    private var cachedTop = 0f

    private var marqueeAnimator: ValueAnimator? = null

    fun setPalette(nextPalette: ScreenEdgeHighlightPalette) {
        if (palette == nextPalette) return
        palette = nextPalette
        sweepShader = buildShader(nextPalette)
        invalidateSelf()
    }

    fun setCornerRadii(radii: ScreenCornerRadii) {
        val next = radii.sanitized()
        if (cornerRadii == next) return
        cornerRadii = next
        geometryDirty = true
        invalidateSelf()
    }

    fun setPhaseDegrees(degrees: Float) {
        val normalized = MarqueeShaderMath.normalizePhaseDegrees(degrees)
        if (phaseDegrees == normalized) return
        phaseDegrees = normalized
        invalidateSelf()
    }

    fun currentCornerRadii(): ScreenCornerRadii = cornerRadii

    override fun start() {
        if (isRunning) return
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !ValueAnimator.areAnimatorsEnabled()) {
            return
        }
        val startPhase = phaseDegrees
        marqueeAnimator = ValueAnimator.ofFloat(startPhase, startPhase + 360f).apply {
            duration = cycleDurationMs.coerceAtLeast(600L)
            interpolator = LinearInterpolator()
            repeatCount = ValueAnimator.INFINITE
            repeatMode = ValueAnimator.RESTART
            addUpdateListener { anim ->
                setPhaseDegrees(anim.animatedValue as Float)
            }
            start()
        }
    }

    override fun stop() {
        val anim = marqueeAnimator ?: return
        marqueeAnimator = null
        anim.cancel()
    }

    override fun isRunning(): Boolean = marqueeAnimator?.isRunning == true

    override fun onBoundsChange(bounds: Rect) {
        super.onBoundsChange(bounds)
        geometryDirty = true
    }

    private fun ensureGeometry(b: Rect): Boolean {
        val width = b.width().toFloat()
        val height = b.height().toFloat()
        if (width <= 0f || height <= 0f) return false

        val left = b.left.toFloat()
        val top = b.top.toFloat()
        if (!geometryDirty &&
            width == cachedWidth &&
            height == cachedHeight &&
            left == cachedLeft &&
            top == cachedTop
        ) {
            return true
        }

        cachedWidth = width
        cachedHeight = height
        cachedLeft = left
        cachedTop = top
        geometryDirty = false

        val outerRadii = cornerRadii.clampedFor(width, height)
        needsOuterClip = outerRadii.needsOuterClipForInset(maxLayerHalfWidthPx)

        outerRect.set(left, top, left + width, top + height)
        outerRadii.writeTo(radiiScratch)
        outerPath.reset()
        outerPath.addRoundRect(outerRect, radiiScratch, Path.Direction.CW)

        val minSide = min(width, height)
        for (i in layers.indices) {
            val effectiveWidth = layers[i].widthPx.coerceAtMost(minSide)
            layerEffectiveWidths[i] = effectiveWidth
            val innerWidth = width - effectiveWidth
            val innerHeight = height - effectiveWidth
            if (effectiveWidth <= 0f || innerWidth <= 0f || innerHeight <= 0f) {
                layerUseFillFallback[i] = effectiveWidth > 0f
                layerPaths[i].reset()
                continue
            }
            layerUseFillFallback[i] = false
            val inset = effectiveWidth * 0.5f
            strokeRect.set(
                left + inset,
                top + inset,
                left + width - inset,
                top + height - inset
            )
            val concentricRadii = outerRadii.insetBy(inset).clampedFor(innerWidth, innerHeight)
            concentricRadii.writeTo(radiiScratch)
            layerPaths[i].reset()
            layerPaths[i].addRoundRect(strokeRect, radiiScratch, Path.Direction.CW)
        }
        return true
    }

    override fun draw(canvas: Canvas) {
        val b = bounds
        if (!ensureGeometry(b)) return

        val saveCount = if (needsOuterClip) {
            canvas.save().also { canvas.clipPath(outerPath) }
        } else {
            -1
        }

        try {
            val effectiveFillAlpha = scaleAlpha(Color.alpha(fillColor), drawableAlpha / 255f)
            if (effectiveFillAlpha > 0) {
                fillPaint.shader = null
                fillPaint.color = (effectiveFillAlpha shl 24) or (fillColor and 0x00FFFFFF)
                canvas.drawPath(outerPath, fillPaint)
            }

            if (layers.isNotEmpty() && drawableAlpha > 0) {
                val (scaleX, scaleY) = MarqueeShaderMath.aspectScale(cachedWidth, cachedHeight)
                val cx = cachedLeft + cachedWidth * 0.5f
                val cy = cachedTop + cachedHeight * 0.5f
                shaderMatrix.setRotate(phaseDegrees)
                shaderMatrix.postScale(scaleX, scaleY)
                shaderMatrix.postTranslate(cx, cy)
                sweepShader.setLocalMatrix(shaderMatrix)

                strokePaint.shader = sweepShader
                for (i in layers.indices) {
                    val effectiveWidth = layerEffectiveWidths[i]
                    if (effectiveWidth <= 0f) continue
                    val layerAlpha = scaleAlpha(drawableAlpha, layers[i].alphaFactor)
                    if (layerAlpha <= 0) continue

                    if (layerUseFillFallback[i]) {
                        fillPaint.shader = sweepShader
                        fillPaint.alpha = layerAlpha
                        canvas.drawPath(outerPath, fillPaint)
                    } else {
                        strokePaint.strokeWidth = effectiveWidth
                        strokePaint.alpha = layerAlpha
                        canvas.drawPath(layerPaths[i], strokePaint)
                    }
                }
            }
        } finally {
            if (saveCount >= 0) {
                canvas.restoreToCount(saveCount)
            }
        }
    }

    override fun setAlpha(alpha: Int) {
        val clamped = alpha.coerceIn(0, 255)
        if (drawableAlpha == clamped) return
        drawableAlpha = clamped
        invalidateSelf()
    }

    override fun setColorFilter(colorFilter: ColorFilter?) {
        fillPaint.colorFilter = colorFilter
        strokePaint.colorFilter = colorFilter
        invalidateSelf()
    }

    @Deprecated("Deprecated in Java")
    override fun getOpacity(): Int = PixelFormat.TRANSLUCENT

    private fun buildShader(p: ScreenEdgeHighlightPalette): SweepGradient =
        SweepGradient(0f, 0f, p.colors, p.positions)

    private fun scaleAlpha(alpha: Int, factor: Float): Int =
        (alpha * factor).roundToInt().coerceIn(0, 255)
}
