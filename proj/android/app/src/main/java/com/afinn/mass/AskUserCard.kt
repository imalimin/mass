package com.afinn.mass

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.afinn.mass.ui.theme.MassColors
import com.afinn.mass.ui.theme.MassType
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import java.text.SimpleDateFormat
import java.util.Locale
import java.util.TimeZone

private const val ASK_USER_AUTO_ADVANCE_MS = 160L

data class QuestionDraftAnswer(
    val selected: List<String> = emptyList(),
    val customText: String = "",
    val text: String = ""
)

fun isInteractionQuestionAnswered(question: InteractionQuestion, draft: QuestionDraftAnswer): Boolean {
    if (question.type == "text") return draft.text.trim().isNotEmpty()
    if (draft.selected.isNotEmpty()) return true
    if (question.allowCustom && draft.customText.trim().isNotEmpty()) return true
    return false
}

fun buildInteractionAnswerItems(
    questions: List<InteractionQuestion>,
    drafts: Map<String, QuestionDraftAnswer>
): List<InteractionAnswerItem> {
    return questions.mapNotNull { q ->
        val d = drafts[q.id] ?: QuestionDraftAnswer()
        if (q.type == "text") {
            val txt = d.text.trim()
            if (txt.isNotEmpty()) InteractionAnswerItem(questionId = q.id, text = txt) else null
        } else {
            val sel = d.selected
            val custom = if (q.allowCustom) d.customText.trim() else ""
            if (sel.isNotEmpty() || custom.isNotEmpty()) {
                InteractionAnswerItem(questionId = q.id, selected = sel, customText = custom)
            } else {
                null
            }
        }
    }
}

fun parseIsoTimestampMillis(raw: String): Long? {
    val trimmed = raw.trim()
    if (trimmed.isEmpty()) return null
    // Normalize fractional seconds (e.g., .123456Z -> .123Z) and Z -> +0000 for minSdk 24 SimpleDateFormat.
    val normalized = trimmed
        .replace(Regex("""\.(\d{3})\d+"""), ".$1")
        .replace(Regex("""Z$"""), "+0000")
        .replace(Regex("""([+-]\d{2}):(\d{2})$"""), "$1$2")
    val patterns = listOf(
        "yyyy-MM-dd'T'HH:mm:ss.SSSZ",
        "yyyy-MM-dd'T'HH:mm:ssZ"
    )
    for (pattern in patterns) {
        val parsed = runCatching {
            SimpleDateFormat(pattern, Locale.US).apply {
                timeZone = TimeZone.getTimeZone("UTC")
                isLenient = false
            }.parse(normalized)?.time
        }.getOrNull()
        if (parsed != null) return parsed
    }
    return null
}

fun formatInteractionRemaining(expiresAt: String, nowMs: Long): String {
    val target = parseIsoTimestampMillis(expiresAt) ?: return ""
    val diffSec = ((target - nowMs) / 1000L).coerceAtLeast(0L)
    if (diffSec == 0L) return "即将自动继续"
    val hours = diffSec / 3600L
    val mins = (diffSec % 3600L) / 60L
    return when {
        hours > 0L -> if (mins > 0L) "${hours}h ${mins}m 后自动继续" else "${hours}h 后自动继续"
        mins > 0L -> "${mins}m 后自动继续"
        else -> "${diffSec}s 后自动继续"
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AskUserCard(
    interaction: PendingInteraction,
    pending: Boolean,
    error: String = "",
    onSubmit: (List<InteractionAnswerItem>) -> Unit,
    onSkip: () -> Unit,
    modifier: Modifier = Modifier
) {
    val questions = interaction.questions
    val total = questions.size
    val isMultiStep = total > 1
    val scope = rememberCoroutineScope()

    var drafts by remember(interaction.callId) {
        mutableStateOf(questions.associate { it.id to QuestionDraftAnswer() })
    }
    var activeStep by remember(interaction.callId) { mutableIntStateOf(0) }
    var nowMs by remember(interaction.callId) { mutableLongStateOf(System.currentTimeMillis()) }
    var autoAdvanceJob by remember(interaction.callId) { mutableStateOf<Job?>(null) }

    fun clearAutoAdvance() {
        autoAdvanceJob?.cancel()
        autoAdvanceJob = null
    }

    LaunchedEffect(interaction.callId) {
        while (true) {
            delay(30_000L)
            nowMs = System.currentTimeMillis()
        }
    }

    DisposableEffect(interaction.callId) {
        onDispose {
            clearAutoAdvance()
        }
    }

    fun goToStep(next: Int) {
        clearAutoAdvance()
        activeStep = next.coerceIn(0, (total - 1).coerceAtLeast(0))
    }

    fun scheduleAutoAdvance(fromStep: Int) {
        clearAutoAdvance()
        if (!isMultiStep || fromStep >= total - 1) return
        autoAdvanceJob = scope.launch {
            delay(ASK_USER_AUTO_ADVANCE_MS)
            autoAdvanceJob = null
            if (activeStep == fromStep) {
                activeStep = (fromStep + 1).coerceAtMost(total - 1)
            }
        }
    }

    fun updateDraft(id: String, updater: (QuestionDraftAnswer) -> QuestionDraftAnswer) {
        val prev = drafts[id] ?: QuestionDraftAnswer()
        drafts = drafts + (id to updater(prev))
    }

    val safeStep = activeStep.coerceIn(0, (total - 1).coerceAtLeast(0))
    val currentQuestion = questions.getOrNull(safeStep)
    val currentDraft = currentQuestion?.let { drafts[it.id] ?: QuestionDraftAnswer() } ?: QuestionDraftAnswer()
    val currentAnswered = currentQuestion?.let { isInteractionQuestionAnswered(it, currentDraft) } ?: false
    val currentMissingRequired = currentQuestion?.required == true && !currentAnswered
    val isLastStep = safeStep >= total - 1
    val firstMissingIndex = questions.indexOfFirst { q ->
        q.required && !isInteractionQuestionAnswered(q, drafts[q.id] ?: QuestionDraftAnswer())
    }
    val canSubmit = questions.all { q ->
        !q.required || isInteractionQuestionAnswered(q, drafts[q.id] ?: QuestionDraftAnswer())
    }
    val remaining = formatInteractionRemaining(interaction.expiresAt, nowMs)
    val customActive = currentDraft.customText.trim().isNotEmpty()

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(14.dp),
        border = BorderStroke(1.dp, MassColors.Focus.copy(alpha = 0.55f)),
        modifier = modifier.fillMaxWidth()
    ) {
        Column(modifier = Modifier.fillMaxWidth()) {
            if (isMultiStep) {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 14.dp, vertical = 10.dp),
                    verticalArrangement = Arrangement.spacedBy(6.dp)
                ) {
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .horizontalScroll(rememberScrollState()),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(4.dp)
                    ) {
                        questions.forEachIndexed { index, q ->
                            val answered = isInteractionQuestionAnswered(q, drafts[q.id] ?: QuestionDraftAnswer())
                            val active = index == safeStep
                            val stepLabel = q.header.ifBlank { "第 ${index + 1} 题" }
                            if (index > 0) {
                                Text(
                                    text = "/",
                                    color = MassColors.Subtle.copy(alpha = 0.6f),
                                    fontSize = MassType.Micro,
                                    modifier = Modifier.padding(horizontal = 2.dp)
                                )
                            }
                            Row(
                                modifier = Modifier
                                    .clip(RoundedCornerShape(8.dp))
                                    .background(if (active) MassColors.AccentSoft else Color.Transparent)
                                    .clickable(enabled = !pending) { goToStep(index) }
                                    .padding(horizontal = 7.dp, vertical = 4.dp),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.spacedBy(5.dp)
                            ) {
                                Box(
                                    modifier = Modifier
                                        .size(18.dp)
                                        .clip(CircleShape)
                                        .background(
                                            when {
                                                answered -> MassColors.Success.copy(alpha = 0.22f)
                                                active -> MassColors.Focus.copy(alpha = 0.25f)
                                                else -> MassColors.SurfaceRaised
                                            }
                                        ),
                                    contentAlignment = Alignment.Center
                                ) {
                                    Text(
                                        text = if (answered) "✓" else "${index + 1}",
                                        color = when {
                                            answered -> MassColors.Success
                                            active -> MassColors.AccentText
                                            else -> MassColors.Muted
                                        },
                                        fontSize = 11.sp,
                                        fontWeight = FontWeight.SemiBold
                                    )
                                }
                                Text(
                                    text = stepLabel,
                                    color = when {
                                        active -> MassColors.Text
                                        answered -> MassColors.Muted
                                        else -> MassColors.Subtle
                                    },
                                    fontSize = MassType.Meta,
                                    fontWeight = if (active) FontWeight.SemiBold else FontWeight.Normal,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis
                                )
                            }
                        }
                    }

                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(6.dp)
                    ) {
                        Text(
                            text = "${safeStep + 1} / $total",
                            color = MassColors.Muted,
                            fontSize = MassType.Meta,
                            fontWeight = FontWeight.Medium
                        )
                        if (remaining.isNotBlank()) {
                            Text(text = "·", color = MassColors.Subtle, fontSize = MassType.Meta)
                            Text(
                                text = remaining,
                                color = MassColors.Subtle,
                                fontSize = MassType.Meta
                            )
                        }
                    }
                }
                HorizontalDivider(color = MassColors.Border.copy(alpha = 0.55f), thickness = 1.dp)
            }

            if (currentQuestion != null) {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 14.dp, vertical = 12.dp),
                    verticalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    FlowRow(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                        verticalArrangement = Arrangement.spacedBy(4.dp)
                    ) {
                        SelectionContainer {
                            Text(
                                text = currentQuestion.prompt,
                                color = MassColors.Text,
                                fontSize = MassType.Body,
                                fontWeight = FontWeight.Medium,
                                lineHeight = 24.sp
                            )
                        }
                        if (currentQuestion.type == "multi_select") {
                            PromptHintTag("可多选")
                        }
                        if (!currentQuestion.required) {
                            PromptHintTag("可选")
                        }
                    }
                    if (!isMultiStep && remaining.isNotBlank()) {
                        Text(
                            text = remaining,
                            color = MassColors.Subtle,
                            fontSize = MassType.Meta
                        )
                    }

                    if (currentQuestion.type == "single_select" || currentQuestion.type == "multi_select") {
                        val isSingle = currentQuestion.type == "single_select"
                        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                            currentQuestion.options.forEach { opt ->
                                val checked = opt.label in currentDraft.selected
                                Surface(
                                    color = if (checked) MassColors.AccentSoft else MassColors.SurfaceRaised,
                                    shape = RoundedCornerShape(10.dp),
                                    border = BorderStroke(
                                        1.dp,
                                        if (checked) MassColors.Focus.copy(alpha = 0.8f) else MassColors.Border.copy(alpha = 0.65f)
                                    ),
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .clickable(enabled = !pending) {
                                            if (isSingle) {
                                                val selecting = !checked
                                                updateDraft(currentQuestion.id) { prev ->
                                                    prev.copy(
                                                        selected = if (selecting) listOf(opt.label) else emptyList(),
                                                        customText = ""
                                                    )
                                                }
                                                if (selecting && isMultiStep && !isLastStep) {
                                                    scheduleAutoAdvance(safeStep)
                                                } else {
                                                    clearAutoAdvance()
                                                }
                                            } else {
                                                updateDraft(currentQuestion.id) { prev ->
                                                    prev.copy(
                                                        selected = if (checked) {
                                                            prev.selected.filterNot { it == opt.label }
                                                        } else {
                                                            prev.selected + opt.label
                                                        }
                                                    )
                                                }
                                            }
                                        }
                                ) {
                                    Row(
                                        modifier = Modifier
                                            .fillMaxWidth()
                                            .padding(horizontal = 11.dp, vertical = 10.dp),
                                        verticalAlignment = Alignment.Top,
                                        horizontalArrangement = Arrangement.spacedBy(10.dp)
                                    ) {
                                        SelectionIndicator(
                                            isRadio = isSingle,
                                            checked = checked,
                                            modifier = Modifier.padding(top = 2.dp)
                                        )
                                        Column(
                                            modifier = Modifier.weight(1f),
                                            verticalArrangement = Arrangement.spacedBy(2.dp)
                                        ) {
                                            Text(
                                                text = opt.label,
                                                color = if (checked) Color.White else MassColors.Text,
                                                fontSize = MassType.Item,
                                                fontWeight = if (checked) FontWeight.Medium else FontWeight.Normal,
                                                lineHeight = MassType.ItemLineHeight
                                            )
                                            if (opt.description.isNotBlank()) {
                                                Text(
                                                    text = opt.description,
                                                    color = MassColors.Muted,
                                                    fontSize = MassType.SubBody,
                                                    lineHeight = MassType.SubBodyLineHeight
                                                )
                                            }
                                        }
                                    }
                                }
                            }

                            if (currentQuestion.allowCustom) {
                                Surface(
                                    color = if (customActive) MassColors.AccentSoft else MassColors.SurfaceRaised,
                                    shape = RoundedCornerShape(10.dp),
                                    border = BorderStroke(
                                        1.dp,
                                        if (customActive) MassColors.Focus.copy(alpha = 0.8f) else MassColors.Border.copy(alpha = 0.65f)
                                    ),
                                    modifier = Modifier.fillMaxWidth()
                                ) {
                                    Row(
                                        modifier = Modifier
                                            .fillMaxWidth()
                                            .padding(horizontal = 11.dp, vertical = 10.dp),
                                        verticalAlignment = Alignment.CenterVertically,
                                        horizontalArrangement = Arrangement.spacedBy(10.dp)
                                    ) {
                                        SelectionIndicator(isRadio = isSingle, checked = customActive)
                                        Box(modifier = Modifier.weight(1f)) {
                                            if (currentDraft.customText.isEmpty()) {
                                                Text(
                                                    text = currentQuestion.placeholder.ifBlank { "其他：直接输入自定义回答…" },
                                                    color = MassColors.Subtle,
                                                    fontSize = MassType.Item
                                                )
                                            }
                                            BasicTextField(
                                                value = currentDraft.customText,
                                                enabled = !pending,
                                                onValueChange = { raw ->
                                                    clearAutoAdvance()
                                                    val clipped = raw.take(4096)
                                                    updateDraft(currentQuestion.id) { prev ->
                                                        prev.copy(
                                                            selected = if (isSingle && clipped.trim().isNotEmpty()) emptyList() else prev.selected,
                                                            customText = clipped
                                                        )
                                                    }
                                                },
                                                textStyle = TextStyle(
                                                    color = MassColors.Text,
                                                    fontSize = MassType.Item,
                                                    lineHeight = MassType.ItemLineHeight
                                                ),
                                                cursorBrush = SolidColor(MassColors.Focus),
                                                modifier = Modifier.fillMaxWidth()
                                            )
                                        }
                                    }
                                }
                            }
                        }
                    }

                    if (currentQuestion.type == "text") {
                        Box(
                            modifier = Modifier
                                .fillMaxWidth()
                                .heightIn(min = 64.dp)
                                .clip(RoundedCornerShape(10.dp))
                                .background(MassColors.SurfaceRaised)
                                .border(1.dp, MassColors.Border.copy(alpha = 0.75f), RoundedCornerShape(10.dp))
                                .padding(horizontal = 11.dp, vertical = 9.dp)
                        ) {
                            if (currentDraft.text.isEmpty()) {
                                Text(
                                    text = currentQuestion.placeholder.ifBlank { "请输入回答…" },
                                    color = MassColors.Subtle,
                                    fontSize = MassType.Item
                                )
                            }
                            BasicTextField(
                                value = currentDraft.text,
                                enabled = !pending,
                                onValueChange = { raw ->
                                    val clipped = raw.take(8192)
                                    updateDraft(currentQuestion.id) { prev -> prev.copy(text = clipped) }
                                },
                                textStyle = TextStyle(
                                    color = MassColors.Text,
                                    fontSize = MassType.Item,
                                    lineHeight = MassType.ItemLineHeight
                                ),
                                cursorBrush = SolidColor(MassColors.Focus),
                                modifier = Modifier.fillMaxWidth()
                            )
                        }
                    }

                    if (isMultiStep && isLastStep && !canSubmit && firstMissingIndex != -1 && firstMissingIndex != safeStep) {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(4.dp)
                        ) {
                            Text(
                                text = "还有必填题未完成：",
                                color = MassColors.Warning,
                                fontSize = MassType.SubBody
                            )
                            Text(
                                text = "前往第 ${firstMissingIndex + 1} 步",
                                color = MassColors.AccentText,
                                fontSize = MassType.SubBody,
                                fontWeight = FontWeight.Medium,
                                modifier = Modifier.clickable(enabled = !pending) { goToStep(firstMissingIndex) }
                            )
                        }
                    }

                    if (error.isNotBlank()) {
                        Text(
                            text = error,
                            color = MassColors.Danger,
                            fontSize = MassType.SubBody
                        )
                    }
                }
            }

            HorizontalDivider(color = MassColors.Border.copy(alpha = 0.55f), thickness = 1.dp)

            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 10.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically
            ) {
                TextButton(
                    enabled = !pending,
                    contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                    onClick = {
                        clearAutoAdvance()
                        onSkip()
                    }
                ) {
                    Text("跳过", color = MassColors.Muted, fontSize = MassType.SubBody)
                }

                Spacer(modifier = Modifier.weight(1f))

                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    if (isMultiStep && safeStep > 0) {
                        TextButton(
                            enabled = !pending,
                            contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                            onClick = { goToStep(safeStep - 1) }
                        ) {
                            Text("上一步", color = MassColors.Text, fontSize = MassType.SubBody)
                        }
                    }

                    if (isMultiStep && !isLastStep) {
                        Button(
                            enabled = !pending && !currentMissingRequired,
                            shape = RoundedCornerShape(8.dp),
                            contentPadding = PaddingValues(horizontal = 14.dp, vertical = 6.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White,
                                disabledContainerColor = MassColors.Hover,
                                disabledContentColor = MassColors.Subtle
                            ),
                            onClick = { goToStep(safeStep + 1) }
                        ) {
                            Text("下一题", fontSize = MassType.SubBody)
                        }
                    } else {
                        Button(
                            enabled = canSubmit && !pending,
                            shape = RoundedCornerShape(8.dp),
                            contentPadding = PaddingValues(horizontal = 14.dp, vertical = 6.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White,
                                disabledContainerColor = MassColors.Hover,
                                disabledContentColor = MassColors.Subtle
                            ),
                            onClick = {
                                clearAutoAdvance()
                                if (!canSubmit || pending) return@Button
                                onSubmit(buildInteractionAnswerItems(questions, drafts))
                            }
                        ) {
                            if (pending) {
                                CircularProgressIndicator(
                                    color = Color.White,
                                    strokeWidth = 2.dp,
                                    modifier = Modifier
                                        .padding(end = 6.dp)
                                        .size(13.dp)
                                )
                            }
                            Text(if (pending) "提交中…" else "提交", fontSize = MassType.SubBody)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun PromptHintTag(text: String) {
    Surface(
        color = MassColors.SurfaceRaised,
        shape = RoundedCornerShape(5.dp),
        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.6f))
    ) {
        Text(
            text = text,
            color = MassColors.Muted,
            fontSize = MassType.Micro,
            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp)
        )
    }
}

@Composable
private fun SelectionIndicator(
    isRadio: Boolean,
    checked: Boolean,
    modifier: Modifier = Modifier
) {
    val shape = if (isRadio) CircleShape else RoundedCornerShape(4.dp)
    Box(
        modifier = modifier
            .size(18.dp)
            .clip(shape)
            .background(
                if (checked && !isRadio) MassColors.Focus else Color.Transparent
            )
            .border(
                width = 1.5.dp,
                color = if (checked) MassColors.Focus else MassColors.Subtle,
                shape = shape
            ),
        contentAlignment = Alignment.Center
    ) {
        if (checked) {
            if (isRadio) {
                Box(
                    modifier = Modifier
                        .size(8.dp)
                        .clip(CircleShape)
                        .background(MassColors.Focus)
                )
            } else {
                Text(
                    text = "✓",
                    color = Color.Black,
                    fontSize = 11.sp,
                    fontWeight = FontWeight.Bold
                )
            }
        }
    }
}
