#!/bin/bash

if [[ $(uname -s) != Linux ]]; then
    echo "S-UI Custom requires Linux." >&2
    exit 1
fi

red='\033[0;31m'
green='\033[0;32m'
yellow='\033[0;33m'
plain='\033[0m'

cur_dir=$(pwd)

#############################################
# Localization
#
# The installer speaks the six languages of the panel UI:
#   en (default), fa, ru, vi, zhcn, zhtw
# Pick one with the SUI_LANG environment variable, e.g.
#   SUI_LANG=fa bash <(curl -Ls .../install.sh)
# When SUI_LANG is unset the system $LANG is used as a hint.
#
# Messages are stored in flat variables (MSG_<lang>_<key>) and read through
# indirect expansion so the script also works on the older bash 3.2.
#############################################

detect_lang() {
    local l="${SUI_LANG:-}"
    if [[ -z "$l" ]]; then
        case "${LANG:-}" in
        fa*) l=fa ;;
        ru*) l=ru ;;
        vi*) l=vi ;;
        zh_TW* | zh_HK* | zh-TW*) l=zhtw ;;
        zh*) l=zhcn ;;
        *) l=en ;;
        esac
    fi
    case "$l" in
    fa | ru | vi | zhcn | zhtw | en) ;;
    zh-cn | zh_cn | zhCN) l=zhcn ;;
    zh-tw | zh_tw | zhTW) l=zhtw ;;
    *) l=en ;;
    esac
    echo "$l"
}
lang=$(detect_lang)

# d <lang> <key> <text> — define a localized message.
d() { eval "MSG_${1}_${2}=\$3"; }

d en root_err "Please run this script with root privilege"
d en os_fail "Failed to check the system OS, please contact the author!"
d en os_release "The OS release is:"
d en unsupported_arch "Unsupported CPU architecture!"
d en installing_base "Installing required packages..."
d en migrating "Migration..."
d en finished_modify "Install/update finished! For security it's recommended to modify panel settings"
d en ask_modify "Do you want to continue with the modification [y/n]? "
d en enter_port "Enter the panel port (leave blank for existing/default value):"
d en enter_path "Enter the panel path (leave blank for existing/default value):"
d en enter_subport "Enter the subscription port (leave blank for existing/default value):"
d en enter_subpath "Enter the subscription path (leave blank for existing/default value):"
d en initializing "Initializing, please wait..."
d en ask_admin "Do you want to change admin credentials [y/n]? "
d en set_user "Please set up your username: "
d en set_pass "Please set up your password: "
d en checksum_ok "Checksum verified."
d en checksum_fail "Checksum does NOT match. The download may be corrupt or tampered with. Aborting."
d en no_checksums "No SHA256SUMS published for this release; skipping checksum verification."
d en checksum_unusable "SHA256SUMS could not be used to verify the download (missing entry, empty file or no sha256sum). Aborting."
d en sums_fetch_fail "Failed to download SHA256SUMS for this release. Aborting."
d en creds_empty "Username and password can not be empty."
d en creds_failed "Failed to set the admin credentials."
d en current_creds "Your current admin credentials:"
d en cancelled "cancel..."
d en fresh_random "this is a fresh installation, will generate random login info for security concerns:"
d en forgot_info "if you forgot your login info, you can type s-ui for configuration menu"
d en upgrade_keep "this is your upgrade, will keep old settings. If you forgot your login info, you can type s-ui for configuration menu"
d en stopping_singbox "Stopping sing-box service..."
d en bin_exists "directory exists yet! Please check the content and delete it manually after migration"
d en got_version "Got s-ui latest version: %s, beginning the installation..."
d en fetch_fail "Failed to fetch s-ui version, it maybe due to Github API restrictions, please try it later"
d en download_fail "Downloading s-ui failed, please be sure that your server can access Github"
d en begin_install "Beginning the install s-ui %s"
d en download_ver_fail "download s-ui %s failed, please check the version exists"
d en extract_fail "Extracting s-ui failed, the archive may be corrupt or the disk is full"
d en broken_bin "The installed s-ui binary does not run, the installation is incomplete"
d en install_finished "installation finished, it is up and running now..."
d en access_panel "You may access the Panel with following URL(s):"
d en executing "Executing..."
d en db_choose "Select the database backend for this new installation:"
d en db_auto "  1) Install local PostgreSQL automatically (recommended)"
d en db_sqlite "  2) SQLite (single file; the default when unconfigured)"
d en db_external "  3) Connect to an existing PostgreSQL instance"
d en db_invalid "Invalid choice; please enter 1, 2 or 3."
d en db_env_failed "Failed to write /etc/s-ui/database.env."
d en pg_install_pkg "Installing PostgreSQL from the system package repository..."
d en pg_install_fail "PostgreSQL could not be installed or started. Install it manually or choose SQLite."
d en pg_not_local "The local PostgreSQL instance listens on a non-loopback address; it was not modified. Choose existing PostgreSQL or fix it manually."
d en pg_existing_conflict "A role or database named sui already exists on this PostgreSQL instance. It was not modified; choose existing PostgreSQL to use it or remove it first."
d en pg_setup_fail "Failed to create the s-ui PostgreSQL role and database."
d en pg_reuse "Existing database configuration found in /etc/s-ui/database.env; keeping it."
d en pg_ext_host "PostgreSQL host [127.0.0.1]: "
d en pg_ext_port "PostgreSQL port [5432]: "
d en pg_ext_db "Database name [sui]: "
d en pg_ext_user "Username [sui]: "
d en pg_ext_pass "Password: "
d en pg_ext_sslmode "sslmode [require]: "
d en pg_tls_required "A remote PostgreSQL host requires TLS: sslmode must be require, verify-ca or verify-full."
d en pg_bad_sslmode "Unsupported sslmode (use disable, allow, prefer, require, verify-ca or verify-full)."
d en pg_connect_fail "Cannot connect to the configured PostgreSQL database. Installation aborted; no SQLite database was created."
d en db_probe_fail "Could not check the configured database. Installation aborted before changing any account."

d fa root_err "لطفاً این اسکریپت را با دسترسی root اجرا کنید"
d fa os_fail "تشخیص سیستم عامل ناموفق بود، لطفاً با سازنده تماس بگیرید!"
d fa os_release "نسخهٔ سیستم عامل:"
d fa unsupported_arch "معماری پردازنده پشتیبانی نمی شود!"
d fa installing_base "در حال نصب پکیج های موردنیاز..."
d fa migrating "در حال مهاجرت پایگاه داده..."
d fa finished_modify "نصب/به روزرسانی به پایان رسید! برای امنیت بهتر است تنظیمات پنل را تغییر دهید"
d fa ask_modify "آیا می خواهید تنظیمات را تغییر دهید [y/n]؟ "
d fa enter_port "پورت پنل را وارد کنید (برای مقدار فعلی/پیش فرض خالی بگذارید):"
d fa enter_path "مسیر پنل را وارد کنید (برای مقدار فعلی/پیش فرض خالی بگذارید):"
d fa enter_subport "پورت اشتراک (subscription) را وارد کنید (برای مقدار فعلی/پیش فرض خالی بگذارید):"
d fa enter_subpath "مسیر اشتراک (subscription) را وارد کنید (برای مقدار فعلی/پیش فرض خالی بگذارید):"
d fa initializing "در حال آماده سازی، لطفاً صبر کنید..."
d fa ask_admin "آیا می خواهید نام کاربری و رمز ادمین را تغییر دهید [y/n]؟ "
d fa set_user "نام کاربری خود را وارد کنید: "
d fa set_pass "رمز عبور خود را وارد کنید: "
d fa checksum_ok "صحت فایل تایید شد."
d fa checksum_fail "مقدار checksum مطابقت ندارد. فایل دانلودشده خراب یا دستکاری شده است. عملیات متوقف شد."
d fa no_checksums "برای این نسخه فایل SHA256SUMS منتشر نشده؛ بررسی checksum انجام نشد."
d fa checksum_unusable "امکان بررسی فایل دانلودشده با SHA256SUMS نبود (ورودی ناموجود، فایل خالی یا نبودن sha256sum). عملیات متوقف شد."
d fa sums_fetch_fail "دانلود فایل SHA256SUMS این نسخه ناموفق بود. عملیات متوقف شد."
d fa creds_empty "نام کاربری و رمز عبور نمی‌توانند خالی باشند."
d fa creds_failed "تنظیم نام کاربری و رمز ادمین ناموفق بود."
d fa current_creds "اطلاعات ورود ادمین فعلی شما:"
d fa cancelled "لغو شد..."
d fa fresh_random "این یک نصب تازه است؛ برای امنیت، اطلاعات ورود تصادفی ساخته می شود:"
d fa forgot_info "اگر اطلاعات ورود را فراموش کردید، دستور s-ui را برای منوی تنظیمات اجرا کنید"
d fa upgrade_keep "این یک ارتقا است و تنظیمات قبلی حفظ می شود. اگر اطلاعات ورود را فراموش کردید، دستور s-ui را برای منوی تنظیمات اجرا کنید"
d fa stopping_singbox "در حال متوقف کردن سرویس sing-box..."
d fa bin_exists "پوشه هنوز وجود دارد! لطفاً محتوای آن را بررسی و پس از مهاجرت به صورت دستی حذف کنید"
d fa got_version "آخرین نسخهٔ s-ui دریافت شد: %s، شروع نصب..."
d fa fetch_fail "دریافت نسخهٔ s-ui ناموفق بود؛ ممکن است به دلیل محدودیت های Github API باشد، بعداً دوباره تلاش کنید"
d fa download_fail "دانلود s-ui ناموفق بود؛ مطمئن شوید سرور شما به Github دسترسی دارد"
d fa begin_install "شروع نصب s-ui نسخهٔ v%s"
d fa download_ver_fail "دانلود s-ui نسخهٔ v%s ناموفق بود؛ لطفاً از وجود این نسخه مطمئن شوید"
d fa extract_fail "استخراج s-ui ناموفق بود؛ ممکن است فایل خراب باشد یا فضای دیسک پر باشد"
d fa broken_bin "باینری نصب‌شدهٔ s-ui اجرا نمی‌شود؛ نصب ناقص است"
d fa install_finished "نصب به پایان رسید و هم اکنون در حال اجراست..."
d fa access_panel "می توانید از طریق آدرس (های) زیر به پنل دسترسی داشته باشید:"
d fa executing "در حال اجرا..."

d ru root_err "Пожалуйста, запустите этот скрипт с правами root"
d ru os_fail "Не удалось определить ОС, пожалуйста, свяжитесь с автором!"
d ru os_release "Версия ОС:"
d ru unsupported_arch "Неподдерживаемая архитектура процессора!"
d ru installing_base "Установка необходимых пакетов..."
d ru migrating "Миграция..."
d ru finished_modify "Установка/обновление завершено! В целях безопасности рекомендуется изменить настройки панели"
d ru ask_modify "Хотите изменить настройки [y/n]? "
d ru enter_port "Введите порт панели (оставьте пустым для текущего/значения по умолчанию):"
d ru enter_path "Введите путь панели (оставьте пустым для текущего/значения по умолчанию):"
d ru enter_subport "Введите порт подписки (оставьте пустым для текущего/значения по умолчанию):"
d ru enter_subpath "Введите путь подписки (оставьте пустым для текущего/значения по умолчанию):"
d ru initializing "Инициализация, пожалуйста, подождите..."
d ru ask_admin "Хотите изменить учётные данные администратора [y/n]? "
d ru set_user "Задайте имя пользователя: "
d ru set_pass "Задайте пароль: "
d ru checksum_ok "Контрольная сумма проверена."
d ru checksum_fail "Контрольная сумма не совпадает. Файл повреждён или подменён. Прерывание."
d ru no_checksums "Для этого релиза нет SHA256SUMS; проверка контрольной суммы пропущена."
d ru checksum_unusable "Не удалось проверить загрузку по SHA256SUMS (нет записи, пустой файл или нет sha256sum). Прерывание."
d ru sums_fetch_fail "Не удалось загрузить SHA256SUMS для этого релиза. Прерывание."
d ru creds_empty "Имя пользователя и пароль не могут быть пустыми."
d ru creds_failed "Не удалось задать учётные данные администратора."
d ru current_creds "Ваши текущие учётные данные администратора:"
d ru cancelled "отмена..."
d ru fresh_random "это новая установка, в целях безопасности будут сгенерированы случайные данные для входа:"
d ru forgot_info "если вы забыли данные для входа, введите s-ui для меню настроек"
d ru upgrade_keep "это обновление, старые настройки сохранятся. Если вы забыли данные для входа, введите s-ui для меню настроек"
d ru stopping_singbox "Остановка службы sing-box..."
d ru bin_exists "каталог всё ещё существует! Проверьте содержимое и удалите его вручную после миграции"
d ru got_version "Получена последняя версия s-ui: %s, начинается установка..."
d ru fetch_fail "Не удалось получить версию s-ui, возможно из-за ограничений Github API, попробуйте позже"
d ru download_fail "Не удалось загрузить s-ui, убедитесь, что ваш сервер имеет доступ к Github"
d ru begin_install "Начинается установка s-ui %s"
d ru download_ver_fail "загрузка s-ui %s не удалась, проверьте существование этой версии"
d ru extract_fail "Не удалось распаковать s-ui: архив повреждён или на диске нет места"
d ru broken_bin "Установленный файл s-ui не запускается, установка неполная"
d ru install_finished "установка завершена, панель запущена и работает..."
d ru access_panel "Вы можете получить доступ к панели по следующим URL:"
d ru executing "Выполнение..."

d vi root_err "Vui lòng chạy tập lệnh này với quyền root"
d vi os_fail "Không thể xác định hệ điều hành, vui lòng liên hệ tác giả!"
d vi os_release "Phiên bản hệ điều hành:"
d vi unsupported_arch "Kiến trúc CPU không được hỗ trợ!"
d vi installing_base "Đang cài đặt các gói cần thiết..."
d vi migrating "Đang di trú..."
d vi finished_modify "Cài đặt/cập nhật hoàn tất! Vì bảo mật, bạn nên chỉnh sửa cài đặt bảng điều khiển"
d vi ask_modify "Bạn có muốn tiếp tục chỉnh sửa [y/n]? "
d vi enter_port "Nhập cổng bảng điều khiển (để trống để giữ giá trị hiện tại/mặc định):"
d vi enter_path "Nhập đường dẫn bảng điều khiển (để trống để giữ giá trị hiện tại/mặc định):"
d vi enter_subport "Nhập cổng subscription (để trống để giữ giá trị hiện tại/mặc định):"
d vi enter_subpath "Nhập đường dẫn subscription (để trống để giữ giá trị hiện tại/mặc định):"
d vi initializing "Đang khởi tạo, vui lòng đợi..."
d vi ask_admin "Bạn có muốn thay đổi thông tin đăng nhập quản trị [y/n]? "
d vi set_user "Vui lòng đặt tên người dùng: "
d vi set_pass "Vui lòng đặt mật khẩu: "
d vi checksum_ok "Đã xác minh checksum."
d vi checksum_fail "Checksum KHÔNG khớp. Tệp tải về có thể bị hỏng hoặc bị can thiệp. Đang hủy."
d vi no_checksums "Bản phát hành này không có SHA256SUMS; bỏ qua xác minh checksum."
d vi checksum_unusable "Không thể dùng SHA256SUMS để xác minh tệp tải về (thiếu mục, tệp rỗng hoặc không có sha256sum). Đang hủy."
d vi sums_fetch_fail "Không tải được SHA256SUMS của bản phát hành này. Đang hủy."
d vi creds_empty "Tên đăng nhập và mật khẩu không được để trống."
d vi creds_failed "Không thể đặt thông tin đăng nhập quản trị."
d vi current_creds "Thông tin đăng nhập quản trị hiện tại của bạn:"
d vi cancelled "đã hủy..."
d vi fresh_random "đây là cài đặt mới, sẽ tạo thông tin đăng nhập ngẫu nhiên vì lý do bảo mật:"
d vi forgot_info "nếu bạn quên thông tin đăng nhập, hãy gõ s-ui để mở menu cấu hình"
d vi upgrade_keep "đây là bản nâng cấp, cài đặt cũ sẽ được giữ lại. Nếu quên thông tin đăng nhập, hãy gõ s-ui để mở menu cấu hình"
d vi stopping_singbox "Đang dừng dịch vụ sing-box..."
d vi bin_exists "thư mục vẫn tồn tại! Vui lòng kiểm tra nội dung và xóa thủ công sau khi di trú"
d vi got_version "Đã lấy phiên bản s-ui mới nhất: %s, bắt đầu cài đặt..."
d vi fetch_fail "Không thể lấy phiên bản s-ui, có thể do giới hạn của Github API, vui lòng thử lại sau"
d vi download_fail "Tải s-ui thất bại, hãy chắc chắn máy chủ của bạn có thể truy cập Github"
d vi begin_install "Bắt đầu cài đặt s-ui %s"
d vi download_ver_fail "tải s-ui %s thất bại, vui lòng kiểm tra phiên bản có tồn tại không"
d vi extract_fail "Giải nén s-ui thất bại, tệp có thể bị hỏng hoặc đĩa đã đầy"
d vi broken_bin "Tệp s-ui đã cài đặt không chạy được, quá trình cài đặt chưa hoàn tất"
d vi install_finished "cài đặt hoàn tất, hiện đang chạy..."
d vi access_panel "Bạn có thể truy cập bảng điều khiển qua (các) URL sau:"
d vi executing "Đang thực thi..."

d zhcn root_err "请使用 root 权限运行此脚本"
d zhcn os_fail "无法检测系统操作系统，请联系作者！"
d zhcn os_release "操作系统版本："
d zhcn unsupported_arch "不支持的 CPU 架构！"
d zhcn installing_base "正在安装所需软件包..."
d zhcn migrating "正在迁移..."
d zhcn finished_modify "安装/更新完成！为了安全，建议修改面板设置"
d zhcn ask_modify "是否继续修改设置 [y/n]？ "
d zhcn enter_port "请输入面板端口（留空则使用现有/默认值）："
d zhcn enter_path "请输入面板路径（留空则使用现有/默认值）："
d zhcn enter_subport "请输入订阅端口（留空则使用现有/默认值）："
d zhcn enter_subpath "请输入订阅路径（留空则使用现有/默认值）："
d zhcn initializing "正在初始化，请稍候..."
d zhcn ask_admin "是否修改管理员账号密码 [y/n]？ "
d zhcn set_user "请设置您的用户名： "
d zhcn set_pass "请设置您的密码： "
d zhcn checksum_ok "校验和已验证。"
d zhcn checksum_fail "校验和不匹配，下载文件可能已损坏或被篡改。已中止。"
d zhcn no_checksums "此版本未发布 SHA256SUMS，已跳过校验和验证。"
d zhcn checksum_unusable "无法使用 SHA256SUMS 验证下载文件（缺少条目、文件为空或缺少 sha256sum）。已中止。"
d zhcn sums_fetch_fail "下载此版本的 SHA256SUMS 失败。已中止。"
d zhcn creds_empty "用户名和密码不能为空。"
d zhcn creds_failed "设置管理员账号密码失败。"
d zhcn current_creds "您当前的管理员登录信息："
d zhcn cancelled "已取消..."
d zhcn fresh_random "这是全新安装，为了安全将生成随机登录信息："
d zhcn forgot_info "如果忘记登录信息，可以输入 s-ui 打开配置菜单"
d zhcn upgrade_keep "这是升级，将保留旧设置。如果忘记登录信息，可以输入 s-ui 打开配置菜单"
d zhcn stopping_singbox "正在停止 sing-box 服务..."
d zhcn bin_exists "目录仍然存在！请检查内容并在迁移后手动删除"
d zhcn got_version "已获取 s-ui 最新版本：%s，开始安装..."
d zhcn fetch_fail "获取 s-ui 版本失败，可能是由于 Github API 限制，请稍后再试"
d zhcn download_fail "下载 s-ui 失败，请确保您的服务器可以访问 Github"
d zhcn begin_install "开始安装 s-ui %s"
d zhcn download_ver_fail "下载 s-ui %s 失败，请检查该版本是否存在"
d zhcn extract_fail "解压 s-ui 失败，压缩包可能已损坏或磁盘空间不足"
d zhcn broken_bin "已安装的 s-ui 程序无法运行，安装不完整"
d zhcn install_finished "安装完成，现已运行..."
d zhcn access_panel "您可以通过以下 URL 访问面板："
d zhcn executing "正在执行..."
d zhcn db_choose "请选择本次全新安装使用的数据库："
d zhcn db_auto "  1) 自动安装本机 PostgreSQL（推荐）"
d zhcn db_sqlite "  2) SQLite（单文件，程序未配置时的默认值）"
d zhcn db_external "  3) 连接已有 PostgreSQL 实例"
d zhcn db_invalid "无效选择，请输入 1、2 或 3。"
d zhcn db_env_failed "写入 /etc/s-ui/database.env 失败。"
d zhcn pg_install_pkg "正在通过系统软件源安装 PostgreSQL..."
d zhcn pg_install_fail "PostgreSQL 安装或启动失败。请手动安装或选择 SQLite。"
d zhcn pg_not_local "本机 PostgreSQL 监听在非回环地址，安装器未修改它。请选择“已有 PostgreSQL”或手动调整。"
d zhcn pg_existing_conflict "该 PostgreSQL 实例上已存在名为 sui 的角色或数据库，安装器未修改它们。请选择“已有 PostgreSQL”或先自行处理。"
d zhcn pg_setup_fail "创建 s-ui PostgreSQL 角色或数据库失败。"
d zhcn pg_reuse "检测到 /etc/s-ui/database.env 已有数据库配置，继续沿用。"
d zhcn pg_ext_host "PostgreSQL 主机 [127.0.0.1]："
d zhcn pg_ext_port "PostgreSQL 端口 [5432]："
d zhcn pg_ext_db "数据库名 [sui]："
d zhcn pg_ext_user "用户名 [sui]："
d zhcn pg_ext_pass "密码："
d zhcn pg_ext_sslmode "sslmode [require]："
d zhcn pg_tls_required "远程 PostgreSQL 主机必须使用 TLS：sslmode 需为 require、verify-ca 或 verify-full。"
d zhcn pg_bad_sslmode "不支持的 sslmode（可用 disable、allow、prefer、require、verify-ca、verify-full）。"
d zhcn pg_connect_fail "无法连接所选 PostgreSQL 数据库，安装已中止；不会改用 SQLite。"
d zhcn db_probe_fail "无法探测已配置数据库，安装已在修改任何账号前中止。"

d zhtw root_err "請使用 root 權限執行此腳本"
d zhtw os_fail "無法偵測系統作業系統，請聯絡作者！"
d zhtw os_release "作業系統版本："
d zhtw unsupported_arch "不支援的 CPU 架構！"
d zhtw installing_base "正在安裝所需套件..."
d zhtw migrating "正在遷移..."
d zhtw finished_modify "安裝/更新完成！為了安全，建議修改面板設定"
d zhtw ask_modify "是否繼續修改設定 [y/n]？ "
d zhtw enter_port "請輸入面板連接埠（留空則使用現有/預設值）："
d zhtw enter_path "請輸入面板路徑（留空則使用現有/預設值）："
d zhtw enter_subport "請輸入訂閱連接埠（留空則使用現有/預設值）："
d zhtw enter_subpath "請輸入訂閱路徑（留空則使用現有/預設值）："
d zhtw initializing "正在初始化，請稍候..."
d zhtw ask_admin "是否修改管理員帳號密碼 [y/n]？ "
d zhtw set_user "請設定您的使用者名稱： "
d zhtw set_pass "請設定您的密碼： "
d zhtw checksum_ok "校驗和已驗證。"
d zhtw checksum_fail "校驗和不相符，下載檔案可能已損毀或被竄改。已中止。"
d zhtw no_checksums "此版本未發布 SHA256SUMS，已略過校驗和驗證。"
d zhtw checksum_unusable "無法使用 SHA256SUMS 驗證下載檔案（缺少項目、檔案為空或缺少 sha256sum）。已中止。"
d zhtw sums_fetch_fail "下載此版本的 SHA256SUMS 失敗。已中止。"
d zhtw creds_empty "使用者名稱與密碼不能為空。"
d zhtw creds_failed "設定管理員帳號密碼失敗。"
d zhtw current_creds "您目前的管理員登入資訊："
d zhtw cancelled "已取消..."
d zhtw fresh_random "這是全新安裝，為了安全將產生隨機登入資訊："
d zhtw forgot_info "如果忘記登入資訊，可以輸入 s-ui 開啟設定選單"
d zhtw upgrade_keep "這是升級，將保留舊設定。如果忘記登入資訊，可以輸入 s-ui 開啟設定選單"
d zhtw stopping_singbox "正在停止 sing-box 服務..."
d zhtw bin_exists "目錄仍然存在！請檢查內容並在遷移後手動刪除"
d zhtw got_version "已取得 s-ui 最新版本：%s，開始安裝..."
d zhtw fetch_fail "取得 s-ui 版本失敗，可能是由於 Github API 限制，請稍後再試"
d zhtw download_fail "下載 s-ui 失敗，請確保您的伺服器可以存取 Github"
d zhtw begin_install "開始安裝 s-ui %s"
d zhtw download_ver_fail "下載 s-ui %s 失敗，請檢查該版本是否存在"
d zhtw extract_fail "解壓 s-ui 失敗，壓縮檔可能已損毀或磁碟空間不足"
d zhtw broken_bin "已安裝的 s-ui 程式無法執行，安裝不完整"
d zhtw install_finished "安裝完成，現已執行..."
d zhtw access_panel "您可以透過以下 URL 存取面板："
d zhtw executing "正在執行..."

# t <key> — return the localized message, falling back to English.
t() {
    local var="MSG_${lang}_$1"
    local val="${!var}"
    if [[ -z "$val" ]]; then
        var="MSG_en_$1"
        val="${!var}"
    fi
    printf '%s' "$val"
}

# check root
[[ $EUID -ne 0 ]] && echo -e "${red}$(t root_err)${plain}\n" && exit 1

# Check OS and set release variable
if [[ -f /etc/os-release ]]; then
    source /etc/os-release
    release=$ID
elif [[ -f /usr/lib/os-release ]]; then
    source /usr/lib/os-release
    release=$ID
else
    echo -e "${red}$(t os_fail)${plain}" >&2
    exit 1
fi
echo -e "$(t os_release) $release"

# Detect the init system (systemd vs OpenRC used by Alpine)
if [[ "$release" == "alpine" ]]; then
    init_system="openrc"
elif command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
    init_system="systemd"
elif command -v rc-service >/dev/null 2>&1; then
    init_system="openrc"
else
    init_system="systemd"
fi

arch() {
    case "$(uname -m)" in
    x86_64 | x64 | amd64) echo 'amd64' ;;
    i*86 | x86) echo '386' ;;
    *) echo "$(t unsupported_arch)" >&2; return 1 ;;
    esac
}

release_arch=$(arch) || exit 1
echo "arch: ${release_arch}"

install_base() {
    echo -e "${yellow}$(t installing_base)${plain}"
    case "${release}" in
    centos | almalinux | rocky | oracle)
        yum install -y -q wget curl tar
        ;;
    fedora | rhel)
        dnf install -y -q wget curl tar
        ;;
    arch | manjaro | parch)
        pacman -S --needed --noconfirm wget curl tar
        ;;
    opensuse-tumbleweed)
        zypper refresh && zypper -q install -y wget curl tar
        ;;
    alpine)
        # Alpine uses apk and OpenRC; bash is needed for the s-ui menu script.
        apk update && apk add --no-cache wget curl tar bash openrc
        ;;
    *)
        apt-get update && apt-get install -y -q wget curl tar
        ;;
    esac
}

# Write an OpenRC service definition (Alpine and other OpenRC systems).
install_openrc_service() {
    cat >/etc/init.d/s-ui <<'EOF'
#!/sbin/openrc-run

description="s-ui Service"
command="/usr/local/s-ui/sui"
command_background=true
directory="/usr/local/s-ui"
pidfile="/run/s-ui.pid"
output_log="/var/log/s-ui.log"
error_log="/var/log/s-ui.log"
respawn_delay=10
supervisor=supervise-daemon

depend() {
    need localmount
    use net dns logger firewall
    after net firewall
}
EOF
    chmod +x /etc/init.d/s-ui
}

# Keep the plaintext credentials in shell variables for the final summary.
# The database only stores a one-way hash, so `sui admin -show` cannot recover
# them; this function is the only place the installer can print the password it
# generated or the operator just typed.
INSTALL_USERNAME=""
INSTALL_PASSWORD=""
INSTALL_CREDS_PRINTED=0

print_install_credentials() {
    if [[ -n "${INSTALL_PASSWORD}" ]]; then
        echo -e "${yellow}$(t current_creds)${plain}"
        printf 'username: %s\npassword: %s\n' "${INSTALL_USERNAME}" "${INSTALL_PASSWORD}"
        INSTALL_CREDS_PRINTED=1
    else
        /usr/local/s-ui/sui admin -show
    fi
}

DB_ENV_FILE="${SUI_DB_ENV_FILE:-/etc/s-ui/database.env}"

# "Is this a fresh install?" comes from the binary for every backend, so the
# installer uses the same environment/file precedence as the service and CLI:
# `sui admin -fresh` exits 0 (no admin yet), 1 (already initialised) and 2
# (connection or configuration error); "cannot tell" aborts instead of being
# mistaken for an existing install.
db_is_fresh() {
    local rc=0
    /usr/local/s-ui/sui admin -fresh || rc=$?
    case "$rc" in
    0) return 0 ;;
    1) return 1 ;;
    *)
        echo -e "${red}$(t db_probe_fail)${plain}" >&2
        exit 1
        ;;
    esac
}

# urlencode prints $1 escaped for use inside a postgres:// URL userinfo.
urlencode() {
    local s="$1" out="" c i
    for ((i = 0; i < ${#s}; i++)); do
        c="${s:i:1}"
        case "$c" in
        [a-zA-Z0-9.~_-]) out+="$c" ;;
        *) out+="$(printf '%%%02X' "'$c")" ;;
        esac
    done
    printf '%s' "$out"
}

# write_db_env stores the selected backend for the service and every CLI.
# Mode 0600 in a 0700 directory; the file is never printed.
write_db_env() {
    local dsn="$1" dir
    dir=$(dirname "$DB_ENV_FILE")
    if [[ ! -d "$dir" ]]; then
        install -d -m 0700 "$dir" || return 1
    fi
    if [[ "$dir" == "/etc/s-ui" ]]; then
        chmod 0700 "$dir" || return 1
    fi
    if ! (umask 077; printf 'SUI_DB_TYPE=postgres\nSUI_DB_DSN=%s\n' "$dsn" >"$DB_ENV_FILE"); then
        return 1
    fi
    chmod 0600 "$DB_ENV_FILE"
}

# Admin SQL runs as the local postgres superuser over the unix socket with the
# statement on stdin, so the generated password never appears in argv.
pg_admin_psql() {
    local db="${1:-postgres}"
    su -s /bin/sh postgres -c "cd / && psql -X -q -v ON_ERROR_STOP=1 -d '$db'"
}

pg_admin_query() {
    su -s /bin/sh postgres -c 'cd / && psql -X -q -t -A -v ON_ERROR_STOP=1 -d postgres'
}

pg_local_listen_is_loopback() {
    local listen entries entry
    listen=$(printf 'SHOW listen_addresses;\n' | pg_admin_query 2>/dev/null) || return 1
    entries=$(printf '%s' "$listen" | tr -d ' ')
    IFS=',' read -r -a parts <<<"$entries"
    [[ ${#parts[@]} -gt 0 ]] || return 1
    for entry in "${parts[@]}"; do
        case "$entry" in
        localhost | 127.0.0.1 | ::1) ;;
        *) return 1 ;;
        esac
    done
    return 0
}

install_local_postgres() {
    echo -e "${yellow}$(t pg_install_pkg)${plain}"
    case "${release}" in
    debian | ubuntu | linuxmint | pop)
        apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq postgresql postgresql-client || return 1
        ;;
    fedora | rhel | centos | almalinux | rocky | oracle)
        dnf install -y -q postgresql-server postgresql-contrib || return 1
        if [[ ! -f /var/lib/pgsql/data/PG_VERSION ]]; then
            postgresql-setup --initdb >/dev/null || return 1
        fi
        ;;
    arch | manjaro | parch)
        pacman -S --needed --noconfirm postgresql || return 1
        if [[ ! -f /var/lib/postgres/data/PG_VERSION ]]; then
            su -s /bin/sh postgres -c 'cd / && initdb -D /var/lib/postgres/data' >/dev/null || return 1
        fi
        ;;
    alpine)
        apk add --no-cache postgresql postgresql-client || return 1
        if [[ ! -f /var/lib/postgresql/data/PG_VERSION ]]; then
            install -d -o postgres -g postgres -m 0700 /var/lib/postgresql/data
            su -s /bin/sh postgres -c 'cd / && initdb -D /var/lib/postgresql/data' >/dev/null || return 1
        fi
        ;;
    *)
        return 1
        ;;
    esac

    if [[ "${init_system}" == "openrc" ]]; then
        rc-update add postgresql default >/dev/null 2>&1 || true
        rc-service postgresql start || rc-service postgresql restart || return 1
    else
        systemctl enable --now postgresql || systemctl restart postgresql || return 1
    fi
    local i
    for i in $(seq 1 30); do
        if printf 'SELECT 1;\n' | pg_admin_query >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    return 1
}

# verify_db_env checks the just-written PostgreSQL configuration before any
# admin account or schema is touched. On failure the env file is removed so a
# later start cannot silently use a broken configuration.
verify_db_env() {
    local rc=0
    /usr/local/s-ui/sui admin -fresh || rc=$?
    case "$rc" in
    0 | 1) return 0 ;;
    *)
        echo -e "${red}$(t pg_connect_fail)${plain}" >&2
        rm -f "$DB_ENV_FILE"
        return 1
        ;;
    esac
}

setup_postgres_auto() {
    if ! install_local_postgres; then
        echo -e "${red}$(t pg_install_fail)${plain}" >&2
        exit 1
    fi
    if ! pg_local_listen_is_loopback; then
        echo -e "${red}$(t pg_not_local)${plain}" >&2
        exit 1
    fi
    local existing
    existing=$(printf "SELECT (SELECT count(*) FROM pg_roles WHERE rolname='sui') + (SELECT count(*) FROM pg_database WHERE datname='sui');\n" | pg_admin_query 2>/dev/null) || {
        echo -e "${red}$(t pg_setup_fail)${plain}" >&2
        exit 1
    }
    if [[ "$existing" != "0" ]]; then
        echo -e "${red}$(t pg_existing_conflict)${plain}" >&2
        exit 1
    fi
    local pg_password
    pg_password=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
    if ! printf "CREATE ROLE sui LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE;\n" "$pg_password" | pg_admin_psql; then
        unset pg_password
        echo -e "${red}$(t pg_setup_fail)${plain}" >&2
        exit 1
    fi
    if ! printf 'CREATE DATABASE sui OWNER sui;\n' | pg_admin_psql; then
        unset pg_password
        echo -e "${red}$(t pg_setup_fail)${plain}" >&2
        exit 1
    fi
    if ! printf 'REVOKE ALL ON DATABASE sui FROM PUBLIC;\nGRANT CONNECT, TEMP ON DATABASE sui TO sui;\nALTER SCHEMA public OWNER TO sui;\n' | pg_admin_psql sui; then
        unset pg_password
        echo -e "${red}$(t pg_setup_fail)${plain}" >&2
        exit 1
    fi
    if ! write_db_env "postgres://sui:${pg_password}@127.0.0.1:5432/sui?sslmode=disable"; then
        unset pg_password
        echo -e "${red}$(t db_env_failed)${plain}" >&2
        exit 1
    fi
    unset pg_password
    if ! verify_db_env; then
        printf 'DROP DATABASE IF EXISTS sui;\nDROP ROLE IF EXISTS sui;\n' | pg_admin_psql >/dev/null 2>&1 || true
        exit 1
    fi
}

setup_postgres_external() {
    local db_host db_port db_name db_user db_password sslmode input local_host=0
    read -r -p "$(t pg_ext_host)" db_host
    db_host="${db_host:-127.0.0.1}"
    read -r -p "$(t pg_ext_port)" db_port
    db_port="${db_port:-5432}"
    read -r -p "$(t pg_ext_db)" db_name
    db_name="${db_name:-sui}"
    read -r -p "$(t pg_ext_user)" db_user
    db_user="${db_user:-sui}"
    read -r -s -p "$(t pg_ext_pass)" db_password
    echo
    if [[ -z "$db_password" ]]; then
        echo -e "${red}$(t creds_empty)${plain}" >&2
        exit 1
    fi
    case "$db_host" in
    localhost | 127.0.0.1 | ::1) local_host=1 ;;
    esac
    read -r -p "$(t pg_ext_sslmode)" input
    sslmode="${input:-require}"
    case "$sslmode" in
    disable | allow | prefer | require | verify-ca | verify-full) ;;
    *)
        unset db_password
        echo -e "${red}$(t pg_bad_sslmode)${plain}" >&2
        exit 1
        ;;
    esac
    if [[ "$local_host" -eq 0 ]]; then
        case "$sslmode" in
        require | verify-ca | verify-full) ;;
        *)
            unset db_password
            echo -e "${red}$(t pg_tls_required)${plain}" >&2
            exit 1
            ;;
        esac
    fi
    local dsn
    dsn="postgres://$(urlencode "$db_user"):$(urlencode "$db_password")@${db_host}:${db_port}/$(urlencode "$db_name")?sslmode=${sslmode}"
    unset db_password
    if ! write_db_env "$dsn"; then
        echo -e "${red}$(t db_env_failed)${plain}" >&2
        exit 1
    fi
    unset dsn
    verify_db_env || exit 1
}

# select_database decides the backend for a fresh interactive install. An
# existing SQLite file or database.env means upgrade/reinstall: keep it. A
# non-interactive fresh run keeps the old SQLite default unless
# SUI_INSTALL_DB_CHOICE names one of auto-pg, sqlite or external-pg.
select_database() {
    if [[ -n "${SUI_DB_TYPE:-}" ]]; then
        return 0
    fi
    if [[ -s "$DB_ENV_FILE" ]]; then
        echo -e "${yellow}$(t pg_reuse)${plain}"
        return 0
    fi
    if [[ -f "${SUI_DB_FOLDER:-/usr/local/s-ui/db}/s-ui.db" ]]; then
        return 0
    fi
    local choice="${SUI_INSTALL_DB_CHOICE:-}"
    if [[ -z "$choice" ]]; then
        if [[ ! -t 0 ]]; then
            return 0
        fi
        echo -e "${yellow}$(t db_choose)${plain}"
        t db_auto
        echo
        t db_sqlite
        echo
        t db_external
        echo
        while true; do
            read -r -p "> " choice || exit 1
            choice="${choice:-1}"
            case "$choice" in
            1 | auto-pg | 2 | sqlite | 3 | external-pg) break ;;
            *) echo -e "${red}$(t db_invalid)${plain}" ;;
            esac
        done
    fi
    case "$choice" in
    1 | auto-pg) setup_postgres_auto ;;
    2 | sqlite) ;;
    3 | external-pg) setup_postgres_external ;;
    *)
        echo -e "${red}$(t db_invalid)${plain}" >&2
        exit 1
        ;;
    esac
}

config_after_install() {
    # Set a random login before any setting command initializes a fresh database.
    if db_is_fresh; then
        local login password result
        login=$(head -c 9 /dev/urandom | base64) || exit 1
        password=$(head -c 24 /dev/urandom | base64) || exit 1
        result=$(/usr/local/s-ui/sui admin -username "$login" -password "$password") || exit 1
        if [[ "$result" != *"reset admin credentials success"* ]]; then
            echo "$(t creds_failed)" >&2
            exit 1
        fi
        INSTALL_USERNAME="$login"
        INSTALL_PASSWORD="$password"
        printf '%s\nusername: %s\npassword: %s\n' "$(t fresh_random)" "$login" "$password"
    fi
    echo -e "${yellow}$(t migrating)${plain}"
    /usr/local/s-ui/sui migrate || exit 1

    echo -e "${yellow}$(t finished_modify)${plain}"
    read -r -p "$(t ask_modify)" config_confirm
    if [[ "${config_confirm}" == "y" || "${config_confirm}" == "Y" ]]; then
        echo -e "${yellow}$(t enter_port)${plain}"
        read -r config_port
        echo -e "${yellow}$(t enter_path)${plain}"
        read -r config_path

        # Sub configuration
        echo -e "${yellow}$(t enter_subport)${plain}"
        read -r config_subPort
        echo -e "${yellow}$(t enter_subpath)${plain}"
        read -r config_subPath

        # Set configs
        echo -e "${yellow}$(t initializing)${plain}"
        params=()
        [ -z "$config_port" ] || params+=(-port "$config_port")
        [ -z "$config_path" ] || params+=(-path "$config_path")
        [ -z "$config_subPort" ] || params+=(-subPort "$config_subPort")
        [ -z "$config_subPath" ] || params+=(-subPath "$config_subPath")
        /usr/local/s-ui/sui setting "${params[@]}"

        read -r -p "$(t ask_admin)" admin_confirm
        if [[ "${admin_confirm}" == "y" || "${admin_confirm}" == "Y" ]]; then
            # First admin credentials. -s so the password does not end up on
            # screen or in the scrollback of a shared terminal.
            read -r -p "$(t set_user)" config_account
            read -r -s -p "$(t set_pass)" config_password
            echo

            # Both have to be non-empty. Passing an empty -password used to
            # store the hash of "", which authenticates anyone who submits an
            # empty password.
            if [[ -z "$config_account" || -z "$config_password" ]]; then
                echo -e "${red}$(t creds_empty)${plain}"
                exit 1
            fi

            # Set credentials
            echo -e "${yellow}$(t initializing)${plain}"
            if ! /usr/local/s-ui/sui admin -username "${config_account}" -password "${config_password}"; then
                echo -e "${red}$(t creds_failed)${plain}"
                exit 1
            fi
            INSTALL_USERNAME="$config_account"
            INSTALL_PASSWORD="$config_password"
        else
            print_install_credentials
        fi
    else
        echo -e "${green}$(t cancelled)${plain}"
    fi
}

prepare_services() {
    if [[ -e "/usr/local/s-ui/bin" ]]; then
        echo -e "###############################################################"
        echo -e "${green}/usr/local/s-ui/bin${red} $(t bin_exists)${plain}"
        echo -e "###############################################################"
    fi
    if [[ "${init_system}" == "systemd" ]]; then
        systemctl daemon-reload
    fi
}

# fetch downloads $1 to $2. --show-progress is wget 1.16+, and older wget
# (CentOS 7) rejects the whole command over it. -q also hides why a download
# failed, so on failure curl retries and prints the reason (TLS, DNS, 404).
fetch() {
    local opts=(-q)
    wget --help 2>&1 | grep -q -- '--show-progress' && opts+=(--show-progress)
    wget "${opts[@]}" -O "$2" "$1" && return 0
    curl -fL --progress-bar -o "$2" "$1"
}

# fetch_sums downloads the release's SHA256SUMS to $2. It returns 0 when the
# file was served, 2 when the release has none (a 404: anything built before
# the file was published) and 1 for any other failure. Only the 404 may skip
# verification; a network error or a stripped download must not quietly
# install an unverified archive.
fetch_sums() {
    local code
    code=$(curl -sL -o "$2" -w '%{http_code}' "$1") || code=""
    case "$code" in
    200) return 0 ;;
    404) return 2 ;;
    *) return 1 ;;
    esac
}

# verify_checksum checks the downloaded archive against the SHA256SUMS file the
# release publishes. Every way of not being able to check -- an empty file, no
# entry for the archive, no sha256sum -- aborts like a mismatch does.
verify_checksum() {
    local archive="$1" sums="$2" name expected actual
    name=$(basename "$archive")

    if [[ ! -s "$sums" ]] || ! command -v sha256sum >/dev/null 2>&1; then
        echo -e "${red}$(t checksum_unusable)${plain}"
        return 1
    fi

    # Matched by filename, and the leading * that sha256sum writes for a binary
    # entry is accepted. Comparing the hashes directly rather than piping into
    # `sha256sum -c` keeps this independent of the working directory, which the
    # paths in a SHA256SUMS file are relative to.
    expected=$(awk -v f="$name" '$2 == f || $2 == "*" f { print $1; exit }' "$sums")
    if [[ -z "$expected" ]]; then
        echo -e "${red}$(t checksum_unusable)${plain}"
        return 1
    fi

    actual=$(sha256sum "$archive" | awk '{ print $1 }')
    if [[ "$expected" != "$actual" ]]; then
        echo -e "${red}$(t checksum_fail)${plain}"
        return 1
    fi
    echo -e "${green}$(t checksum_ok)${plain}"
}

install_s-ui() {
    # A private directory, not /tmp itself. The old path was predictable, so on
    # a shared host another user could pre-create the archive or the extracted
    # tree and have root install it.
    workdir=$(mktemp -d "${TMPDIR:-/tmp}/s-ui-install.XXXXXXXX") || exit 1
    trap 'rm -rf "$workdir"' EXIT
    cd "$workdir" || exit 1

    local archive="$workdir/s-ui-linux-${release_arch}.tar.gz"
    local sums="$workdir/SHA256SUMS"

    if [ $# == 0 ]; then
        last_version=$(curl -Ls "https://api.github.com/repos/beacon8/s-ui-custom/releases/latest" | grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/')
        if [[ ! -n "$last_version" ]]; then
            echo -e "${red}$(t fetch_fail)${plain}"
            exit 1
        fi
        printf "${green}$(t got_version)${plain}\n" "${last_version}"
    else
        last_version=$1
        printf "$(t begin_install)\n" "$1"
    fi

    # No --no-check-certificate. It was on every download here, which turns the
    # whole install into an unauthenticated fetch: anyone able to intercept it
    # chooses the binary that then runs as root.
    local base="https://github.com/beacon8/s-ui-custom/releases/download/${last_version}"
    if ! fetch "${base}/s-ui-linux-${release_arch}.tar.gz" "$archive"; then
        if [ $# == 0 ]; then
            echo -e "${red}$(t download_fail)${plain}"
        else
            printf "${red}$(t download_ver_fail)${plain}\n" "$1"
        fi
        exit 1
    fi
    fetch_sums "${base}/SHA256SUMS" "$sums"
    case $? in
    0) verify_checksum "$archive" "$sums" || exit 1 ;;
    2) echo -e "${red}$(t checksum_unusable)${plain}" >&2; exit 1 ;;
    *)
        echo -e "${red}$(t sums_fetch_fail)${plain}"
        exit 1
        ;;
    esac

    if ! tar zxf "$archive" -C "$workdir"; then
        echo -e "${red}$(t extract_fail)${plain}"
        df -h "$workdir" /usr/local 2>/dev/null
        exit 1
    fi
    rm -f "$archive"

    chmod +x s-ui/sui s-ui/s-ui.sh
    if ! ./s-ui/sui -v >/dev/null; then
        echo "$(t broken_bin)" >&2
        exit 1
    fi
    if [[ -e /usr/local/s-ui/ ]]; then
        if [[ "${init_system}" == "systemd" ]]; then
            systemctl stop s-ui
        elif [[ "${init_system}" == "openrc" ]]; then
            rc-service s-ui stop 2>/dev/null
        fi
    fi

    cp s-ui/s-ui.sh /usr/bin/s-ui || exit 1
    if ! cp -rf s-ui /usr/local/; then
        echo -e "${red}$(t extract_fail)${plain}"
        df -h /usr/local 2>/dev/null
        rm -rf s-ui
        exit 1
    fi
    if ! /usr/local/s-ui/sui -v >/dev/null 2>&1; then
        echo -e "${red}$(t broken_bin)${plain}"
        df -h /usr/local 2>/dev/null
        rm -rf s-ui
        exit 1
    fi
    if [[ "${init_system}" == "systemd" ]]; then
        cp -f s-ui/*.service /etc/systemd/system/
    fi
    rm -rf s-ui

    select_database
    config_after_install
    prepare_services

    if [[ "${init_system}" == "openrc" ]]; then
        install_openrc_service
        rc-update add s-ui default
        rc-service s-ui restart || exit 1
    else
        systemctl enable s-ui --now || exit 1
    fi

    printf "${green}s-ui ${last_version}${plain} $(t install_finished)\n"
    echo -e "$(t access_panel)${green}"
    /usr/local/s-ui/sui uri
    echo -e "${plain}"
    echo -e ""
    s-ui help
    if [[ -n "${INSTALL_PASSWORD}" && "${INSTALL_CREDS_PRINTED}" -eq 0 ]]; then
        echo -e ""
        print_install_credentials
    fi
}

echo -e "${green}$(t executing)${plain}"
install_base || exit 1
install_s-ui "$@"
