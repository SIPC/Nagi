package ink.sipc.nagi.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.ModalBottomSheetProperties
import androidx.compose.material3.Text
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp

/**
 * NagiDialog：从底部出现的确认框。标题、说明，下面是「取消」和操作按钮（并排，各占一半）。
 * [danger] 时操作按钮是红色（删除、退出、吊销）。[content] 放在说明下面（输入框、错误）。[busy] 时操作按钮转圈、不能关。
 */
@Composable
fun NagiDialog(
    title: String,
    confirm: String,
    cancel: String,
    onConfirm: () -> Unit,
    onDismiss: () -> Unit,
    text: String? = null,
    danger: Boolean = false,
    busy: Boolean = false,
    confirmEnabled: Boolean = true,
    content: @Composable ColumnScope.() -> Unit = {},
) {
    NagiConfirmationSheet(onDismiss, busy = busy) {
        Text(title, style = NagiTheme.type.section, color = NagiTheme.colors.foreground)
        if (text != null) {
            Spacer(Modifier.height(8.dp))
            Text(text, style = NagiTheme.type.body, color = NagiTheme.colors.mutedForeground)
        }
        content()
        Spacer(Modifier.height(20.dp))
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
            NagiButton(cancel, onDismiss, Modifier.weight(1f), variant = ButtonVariant.Outline, enabled = !busy, wrapText = true)
            NagiButton(
                confirm, onConfirm, Modifier.weight(1f),
                variant = if (danger) ButtonVariant.Destructive else ButtonVariant.Primary, loading = busy,
                enabled = confirmEnabled, wrapText = true,
            )
        }
    }
}

/** 共用确认面板。审批不允许点遮罩关闭，提交中也不允许返回关闭。 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun NagiConfirmationSheet(
    onDismiss: () -> Unit,
    busy: Boolean,
    dismissOnClickOutside: Boolean = true,
    content: @Composable ColumnScope.() -> Unit,
) {
    ModalBottomSheet(
        onDismissRequest = { if (!busy) onDismiss() },
        sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        sheetMaxWidth = 420.dp,
        sheetGesturesEnabled = false,
        shape = RoundedCornerShape(topStart = 8.dp, topEnd = 8.dp),
        containerColor = NagiTheme.colors.card,
        dragHandle = null,
        properties = ModalBottomSheetProperties(
            shouldDismissOnBackPress = !busy,
            shouldDismissOnClickOutside = dismissOnClickOutside && !busy,
        ),
    ) {
        Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(20.dp), content = content)
    }
}
