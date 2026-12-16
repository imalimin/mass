package com.afinn.mass.control

import kotlin.math.abs

internal data class ScreenRegion(val left: Int, val top: Int, val right: Int, val bottom: Int) {
    init {
        require(left in 0..999 && top in 0..999 && right in (left + 1)..1000 &&
            bottom in (top + 1)..1000)
    }
}

internal class ScreenSample(
    private val width: Int,
    private val height: Int,
    private val pixels: IntArray
) {
    fun differsFrom(other: ScreenSample, region: ScreenRegion): Boolean {
        if (width != other.width || height != other.height) return true
        val left = region.left * width / 1000
        val right = (region.right * width + 999) / 1000
        val top = region.top * height / 1000
        val bottom = (region.bottom * height + 999) / 1000
        var changedTiles = 0
        var tileCount = 0
        for (y in top until bottom step 4) {
            for (x in left until right step 4) {
                var difference = 0
                var count = 0
                for (row in y until minOf(y + 4, bottom)) {
                    for (col in x until minOf(x + 4, right)) {
                        val a = pixels[row * width + col]
                        val b = other.pixels[row * width + col]
                        difference += abs((a shr 16 and 255) - (b shr 16 and 255)) +
                            abs((a shr 8 and 255) - (b shr 8 and 255)) +
                            abs((a and 255) - (b and 255))
                        count++
                    }
                }
                tileCount++
                if (difference >= count * 3 * 14) changedTiles++
            }
        }
        return changedTiles >= minOf(3, tileCount)
    }
}

internal class ScreenChange(private val baseline: ScreenSample, private val region: ScreenRegion) {
    private var candidate: ScreenSample? = null

    fun confirm(sample: ScreenSample): Boolean {
        if (!sample.differsFrom(baseline, region)) {
            candidate = null
            return false
        }
        val previous = candidate
        candidate = sample
        return previous != null && !sample.differsFrom(previous, region)
    }
}
