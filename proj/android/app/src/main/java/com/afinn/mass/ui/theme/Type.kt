package com.afinn.mass.ui.theme

import androidx.compose.material3.Typography
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.sp

/**
 * Unified typography scale anchored to the chat message body baseline (16.sp / 25.sp).
 */
object MassType {
    val HeroTitle = 20.sp
    val TopBarTitle = 19.sp
    val SheetTitle = 17.sp
    val Body = 16.sp
    val BodyLineHeight = 25.sp
    val Item = 15.sp
    val ItemLineHeight = 22.sp
    val SubBody = 14.sp
    val SubBodyLineHeight = 21.sp
    val Meta = 13.sp
    val MetaLineHeight = 19.sp
    val Micro = 12.sp
    val MicroLineHeight = 16.sp
}

val Typography = Typography(
    headlineSmall = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.SemiBold,
        fontSize = MassType.HeroTitle,
        lineHeight = 28.sp,
        letterSpacing = 0.sp
    ),
    titleLarge = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.SemiBold,
        fontSize = MassType.TopBarTitle,
        lineHeight = 26.sp,
        letterSpacing = 0.sp
    ),
    titleMedium = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.SemiBold,
        fontSize = MassType.SheetTitle,
        lineHeight = 24.sp,
        letterSpacing = 0.sp
    ),
    titleSmall = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.SemiBold,
        fontSize = MassType.Item,
        lineHeight = MassType.ItemLineHeight,
        letterSpacing = 0.sp
    ),
    bodyLarge = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Normal,
        fontSize = MassType.Body,
        lineHeight = MassType.BodyLineHeight,
        letterSpacing = 0.sp
    ),
    bodyMedium = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Normal,
        fontSize = MassType.Item,
        lineHeight = MassType.ItemLineHeight,
        letterSpacing = 0.sp
    ),
    bodySmall = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Normal,
        fontSize = MassType.SubBody,
        lineHeight = MassType.SubBodyLineHeight,
        letterSpacing = 0.sp
    ),
    labelLarge = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Medium,
        fontSize = MassType.SubBody,
        lineHeight = 20.sp,
        letterSpacing = 0.sp
    ),
    labelMedium = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Medium,
        fontSize = MassType.Meta,
        lineHeight = MassType.MetaLineHeight,
        letterSpacing = 0.1.sp
    ),
    labelSmall = TextStyle(
        fontFamily = FontFamily.Default,
        fontWeight = FontWeight.Medium,
        fontSize = MassType.Micro,
        lineHeight = MassType.MicroLineHeight,
        letterSpacing = 0.1.sp
    )
)
