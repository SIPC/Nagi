package ink.sipc.nagi.security

import java.util.Locale

/** 界面现在是不是中文。请求面板时的 Accept-Language 和下面的 [byLanguage] 都按它。 */
fun isChinese(): Boolean = Locale.getDefault().language == "zh"

/** 没有 Context、取不到字符串资源的底层代码（网络、密钥）写会显示给用户的错误时用。 */
fun byLanguage(zh: String, en: String): String = if (isChinese()) zh else en
