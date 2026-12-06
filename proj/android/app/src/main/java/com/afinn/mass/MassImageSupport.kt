package com.afinn.mass

import android.content.Context
import android.graphics.BitmapFactory
import android.net.Uri
import android.util.LruCache
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectTransformGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import com.afinn.mass.ui.theme.MassColors
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import java.util.UUID

const val MAX_IMAGE_UPLOAD_BYTES: Long = 20L * 1024L * 1024L
const val MAX_IMAGES_PER_TURN: Int = 8

private val SUPPORTED_IMAGE_MEDIA_TYPES = setOf(
    "image/jpeg",
    "image/png",
    "image/webp",
    "image/gif"
)

private val IMAGE_EXT_MEDIA_TYPES = mapOf(
    "jpg" to "image/jpeg",
    "jpeg" to "image/jpeg",
    "png" to "image/png",
    "webp" to "image/webp",
    "gif" to "image/gif"
)

fun isSupportedImageMediaType(mediaType: String?): Boolean {
    val base = mediaType?.substringBefore(';')?.trim()?.lowercase().orEmpty()
    return base == "image/jpg" || base in SUPPORTED_IMAGE_MEDIA_TYPES
}

fun resolveImageMediaType(mimeType: String?, fileName: String): String {
    val raw = mimeType?.substringBefore(';')?.trim()?.lowercase().orEmpty()
    if (raw == "image/jpg") return "image/jpeg"
    if (raw in SUPPORTED_IMAGE_MEDIA_TYPES) return raw
    val ext = fileName.substringAfterLast('.', "").lowercase()
    return IMAGE_EXT_MEDIA_TYPES[ext].orEmpty()
}

data class PendingLocalImage(
    val localId: String = UUID.randomUUID().toString(),
    val uri: Uri,
    val name: String,
    val mediaType: String,
    val sizeBytes: Long,
    val uploadedAttachment: AttachmentInfo? = null
)

data class LightboxImage(
    val name: String,
    val objectId: String = "",
    val localUri: Uri? = null,
    val width: Int = 0,
    val height: Int = 0
)

object MassImageCache {
    private data class CachedBitmap(val bitmap: ImageBitmap, val sizeKb: Int)

    // ~16 MiB for thumbnails + ~32 MiB for full previews
    private val cache = object : LruCache<String, CachedBitmap>(48 * 1024) {
        override fun sizeOf(key: String, value: CachedBitmap): Int = value.sizeKb.coerceAtLeast(1)
    }

    fun get(key: String): ImageBitmap? = cache.get(key)?.bitmap

    fun put(key: String, bitmap: ImageBitmap) {
        val kb = ((bitmap.width.toLong() * bitmap.height.toLong() * 4L) / 1024L).toInt().coerceAtLeast(1)
        cache.put(key, CachedBitmap(bitmap, kb))
    }

    fun decodeScaledBytes(bytes: ByteArray, maxDimension: Int): ImageBitmap? {
        if (bytes.isEmpty()) return null
        val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        BitmapFactory.decodeByteArray(bytes, 0, bytes.size, bounds)
        if (bounds.outWidth <= 0 || bounds.outHeight <= 0) return null
        val sampleSize = computeInSampleSize(bounds.outWidth, bounds.outHeight, maxDimension)
        val opts = BitmapFactory.Options().apply { inSampleSize = sampleSize }
        return BitmapFactory.decodeByteArray(bytes, 0, bytes.size, opts)?.asImageBitmap()
    }

    fun decodeScaledUri(context: Context, uri: Uri, maxDimension: Int): ImageBitmap? {
        val cr = context.contentResolver
        val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        cr.openInputStream(uri)?.use { BitmapFactory.decodeStream(it, null, bounds) }
        if (bounds.outWidth <= 0 || bounds.outHeight <= 0) return null
        val sampleSize = computeInSampleSize(bounds.outWidth, bounds.outHeight, maxDimension)
        val opts = BitmapFactory.Options().apply { inSampleSize = sampleSize }
        return cr.openInputStream(uri)?.use { BitmapFactory.decodeStream(it, null, opts) }?.asImageBitmap()
    }

    private fun computeInSampleSize(width: Int, height: Int, maxDimension: Int): Int {
        var sample = 1
        var w = width
        var h = height
        while (w > maxDimension * 2 || h > maxDimension * 2) {
            w /= 2
            h /= 2
            sample *= 2
        }
        return sample.coerceAtLeast(1)
    }
}

@Composable
fun LocalUriThumbnail(
    uri: Uri,
    contentDescription: String,
    modifier: Modifier = Modifier,
    onClick: (() -> Unit)? = null
) {
    val context = LocalContext.current
    val cacheKey = "local-thumb:$uri"
    var bitmap by remember(cacheKey) { mutableStateOf(MassImageCache.get(cacheKey)) }

    LaunchedEffect(cacheKey) {
        if (bitmap == null) {
            val loaded = withContext(Dispatchers.IO) {
                runCatching { MassImageCache.decodeScaledUri(context, uri, maxDimension = 320) }.getOrNull()
            }
            if (loaded != null) {
                MassImageCache.put(cacheKey, loaded)
                bitmap = loaded
            }
        }
    }

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(10.dp),
        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.75f)),
        modifier = modifier.then(if (onClick != null) Modifier.clickable(onClick = onClick) else Modifier)
    ) {
        val img = bitmap
        if (img != null) {
            Image(
                bitmap = img,
                contentDescription = contentDescription,
                contentScale = ContentScale.Crop,
                modifier = Modifier.fillMaxSize()
            )
        } else {
            Box(
                modifier = Modifier.fillMaxSize(),
                contentAlignment = Alignment.Center
            ) {
                CircularProgressIndicator(
                    color = MassColors.Focus,
                    strokeWidth = 2.dp,
                    modifier = Modifier.size(18.dp)
                )
            }
        }
    }
}

@Composable
fun RemoteAttachmentThumbnail(
    baseUrl: String,
    token: String,
    spaceId: String,
    attachment: AttachmentInfo,
    fallbackUri: Uri? = null,
    modifier: Modifier = Modifier,
    onClick: () -> Unit
) {
    val context = LocalContext.current
    val objectId = attachment.objectId
    val cacheKey = if (objectId.isNotBlank()) "remote-thumb:$spaceId:$objectId" else "local-thumb:$fallbackUri"
    var bitmap by remember(cacheKey) { mutableStateOf(MassImageCache.get(cacheKey)) }
    var failed by remember(cacheKey) { mutableStateOf(false) }

    LaunchedEffect(cacheKey, baseUrl, token, spaceId, objectId, fallbackUri) {
        if (bitmap != null) return@LaunchedEffect
        failed = false
        val loaded = withContext(Dispatchers.IO) {
            if (objectId.isNotBlank()) {
                runCatching {
                    val bytes = MassOpenApiClient.downloadPayloadBytes(
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        objectId = objectId,
                        inline = true
                    )
                    MassImageCache.decodeScaledBytes(bytes, maxDimension = 420)
                }.getOrNull()
            } else null
        } ?: if (fallbackUri != null) {
            withContext(Dispatchers.IO) {
                runCatching { MassImageCache.decodeScaledUri(context, fallbackUri, maxDimension = 420) }.getOrNull()
            }
        } else null

        if (loaded != null) {
            MassImageCache.put(cacheKey, loaded)
            bitmap = loaded
        } else {
            failed = true
        }
    }

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(10.dp),
        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.75f)),
        modifier = modifier.clickable(onClick = onClick)
    ) {
        val img = bitmap
        when {
            img != null -> {
                Image(
                    bitmap = img,
                    contentDescription = attachment.name,
                    contentScale = ContentScale.Crop,
                    modifier = Modifier.fillMaxSize()
                )
            }
            failed -> {
                Box(
                    modifier = Modifier
                        .fillMaxSize()
                        .padding(6.dp),
                    contentAlignment = Alignment.Center
                ) {
                    Text(
                        text = attachment.name.ifBlank { "图片" },
                        color = MassColors.Muted,
                        fontSize = 11.sp,
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis
                    )
                }
            }
            else -> {
                Box(
                    modifier = Modifier.fillMaxSize(),
                    contentAlignment = Alignment.Center
                ) {
                    CircularProgressIndicator(
                        color = MassColors.Focus,
                        strokeWidth = 2.dp,
                        modifier = Modifier.size(18.dp)
                    )
                }
            }
        }
    }
}

@Composable
fun ImageLightboxDialog(
    image: LightboxImage,
    baseUrl: String,
    token: String,
    spaceId: String,
    onDismiss: () -> Unit
) {
    val context = LocalContext.current
    val cacheKey = if (image.objectId.isNotBlank()) "remote-full:$spaceId:${image.objectId}" else "local-full:${image.localUri}"
    var bitmap by remember(cacheKey) { mutableStateOf(MassImageCache.get(cacheKey)) }
    var errorText by remember(cacheKey) { mutableStateOf("") }
    var scale by remember(cacheKey) { mutableFloatStateOf(1f) }
    var offset by remember(cacheKey) { mutableStateOf(Offset.Zero) }

    LaunchedEffect(cacheKey, baseUrl, token, spaceId, image.objectId, image.localUri) {
        if (bitmap != null) return@LaunchedEffect
        errorText = ""
        val loaded = withContext(Dispatchers.IO) {
            if (image.objectId.isNotBlank()) {
                runCatching {
                    val bytes = MassOpenApiClient.downloadPayloadBytes(
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        objectId = image.objectId,
                        inline = true
                    )
                    MassImageCache.decodeScaledBytes(bytes, maxDimension = 2048)
                }.getOrElse {
                    errorText = it.message ?: "加载图片失败"
                    null
                }
            } else if (image.localUri != null) {
                runCatching {
                    MassImageCache.decodeScaledUri(context, image.localUri, maxDimension = 2048)
                }.getOrElse {
                    errorText = it.message ?: "读取图片失败"
                    null
                }
            } else {
                errorText = "图片地址不可用"
                null
            }
        }
        if (loaded != null) {
            MassImageCache.put(cacheKey, loaded)
            bitmap = loaded
        } else if (errorText.isBlank()) {
            errorText = "无法解码图片"
        }
    }

    Dialog(
        onDismissRequest = onDismiss,
        properties = DialogProperties(usePlatformDefaultWidth = false)
    ) {
        Box(
            modifier = Modifier
                .fillMaxSize()
                .background(Color.Black.copy(alpha = 0.92f))
        ) {
            val img = bitmap
            when {
                img != null -> {
                    Box(
                        modifier = Modifier
                            .fillMaxSize()
                            .pointerInput(cacheKey) {
                                detectTransformGestures { _, pan, zoom, _ ->
                                    val nextScale = (scale * zoom).coerceIn(1f, 4f)
                                    scale = nextScale
                                    offset = if (nextScale > 1f) offset + pan else Offset.Zero
                                }
                            },
                        contentAlignment = Alignment.Center
                    ) {
                        Image(
                            bitmap = img,
                            contentDescription = image.name,
                            contentScale = ContentScale.Fit,
                            modifier = Modifier
                                .fillMaxSize()
                                .padding(horizontal = 12.dp, vertical = 64.dp)
                                .graphicsLayer(
                                    scaleX = scale,
                                    scaleY = scale,
                                    translationX = offset.x,
                                    translationY = offset.y
                                )
                        )
                    }
                }
                errorText.isNotBlank() -> {
                    Box(
                        modifier = Modifier
                            .fillMaxSize()
                            .padding(24.dp),
                        contentAlignment = Alignment.Center
                    ) {
                        Text(
                            text = errorText,
                            color = MassColors.Danger,
                            fontSize = 14.sp
                        )
                    }
                }
                else -> {
                    Box(
                        modifier = Modifier.fillMaxSize(),
                        contentAlignment = Alignment.Center
                    ) {
                        CircularProgressIndicator(color = MassColors.Focus, strokeWidth = 2.5.dp)
                    }
                }
            }

            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .align(Alignment.TopCenter)
                    .background(Color.Black.copy(alpha = 0.55f))
                    .padding(horizontal = 16.dp, vertical = 12.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.SpaceBetween
            ) {
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = image.name.ifBlank { "图片预览" },
                        color = Color.White,
                        fontSize = 14.sp,
                        fontWeight = FontWeight.Medium,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis
                    )
                    if (image.width > 0 && image.height > 0) {
                        Text(
                            text = "${image.width} × ${image.height}",
                            color = MassColors.Muted,
                            fontSize = 11.5.sp
                        )
                    }
                }
                IconButton(onClick = onDismiss) {
                    Icon(
                        imageVector = Icons.Default.Close,
                        contentDescription = "关闭预览",
                        tint = Color.White
                    )
                }
            }
        }
    }
}
