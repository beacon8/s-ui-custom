<template>
  <div
    class="login-page"
    :class="{ 'is-dark': isDarkTheme }"
  >
    <div
      class="login-grid"
      aria-hidden="true"
    />

    <div class="login-tools">
      <a-select
        v-model:value="$i18n.locale"
        :options="languages"
        :field-names="{ label: 'title', value: 'value' }"
        class="login-lang"
        size="small"
        variant="borderless"
        @change="(val: any) => changeLocale(val)"
      />
      <a-dropdown :trigger="['click']">
        <a-button
          :aria-label="$t('a11y.theme')"
          type="text"
          shape="circle"
          size="small"
        >
          <template #icon>
            <AppIcon name="theme-light-dark" />
          </template>
        </a-button>
        <template #overlay>
          <a-menu :selected-keys="themes.filter(th => isActiveTheme(th.value)).map(th => th.value)">
            <a-menu-item
              v-for="th in themes"
              :key="th.value"
              @click="changeTheme(th.value)"
            >
              <template #icon>
                <AppIcon :name="th.icon" />
              </template>
              {{ $t(`theme.${th.value}`) }}
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>
    </div>

    <main class="login-card">
      <img
        class="login-logo"
        :src="logoUrl"
        alt="S-UI"
      >
      <h1 class="login-title">
        {{ $t('login.welcome') }}
      </h1>

      <a-form
        :model="formState"
        layout="vertical"
        class="login-form"
        @finish="login"
      >
        <a-form-item
          :label="$t('login.username')"
          name="username"
          :rules="[{ required: true, message: $t('login.unRules') }]"
        >
          <a-input
            v-model:value="formState.username"
            size="large"
            autocomplete="username"
            :placeholder="$t('login.username')"
          >
            <template #prefix>
              <UserOutlined />
            </template>
          </a-input>
        </a-form-item>
        <a-form-item
          :label="$t('login.password')"
          name="password"
          :rules="[{ required: true, message: $t('login.pwRules') }]"
        >
          <a-input-password
            v-model:value="formState.password"
            size="large"
            autocomplete="current-password"
            :placeholder="$t('login.password')"
          >
            <template #prefix>
              <LockOutlined />
            </template>
          </a-input-password>
        </a-form-item>
        <a-button
          :loading="loading"
          html-type="submit"
          type="primary"
          size="large"
          block
          class="login-submit"
        >
          {{ $t('login.submit') }}
        </a-button>
      </a-form>
    </main>
  </div>
</template>

<script lang="ts" setup>
import { reactive, ref } from "vue"
import { UserOutlined, LockOutlined } from '@ant-design/icons-vue'
import { i18n, languages } from '@/locales'
import { useRouter } from 'vue-router'
import HttpUtil from '@/plugins/httputil'
import { setAuthenticated } from '@/plugins/auth'
import { isDarkTheme, useThemeSwitcher } from '@/composables/useThemeSwitcher'
import logoUrl from '@/assets/logo.svg'

const { themes, changeTheme, isActiveTheme } = useThemeSwitcher()

const formState = reactive({
  username: '',
  password: '',
})

const loading = ref(false)
const router = useRouter()

const login = async () => {
  if (formState.username == '' || formState.password == '') return
  loading.value = true
  const response = await HttpUtil.post('api/login', { user: formState.username, pass: formState.password })
  if (response.success) {
    setAuthenticated()
    setTimeout(() => {
      loading.value = false
      router.push('/')
    }, 500)
  } else {
    loading.value = false
  }
}

const changeLocale = (l: string | null) => {
  const next = l ?? 'en'
  i18n.global.locale.value = next as typeof i18n.global.locale.value
  localStorage.setItem('locale', next)
}
</script>

<style scoped>
.login-page {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 100vh;
  padding: 32px 16px;
  overflow: hidden;
  background:
    radial-gradient(720px 420px at 82% 8%, rgba(167, 243, 208, 0.55), transparent 65%),
    radial-gradient(760px 520px at 12% 90%, rgba(221, 214, 254, 0.75), transparent 68%),
    linear-gradient(135deg, #f7f5ff 0%, #f4fbf7 52%, #fbf7ff 100%);
}

.login-grid {
  position: absolute;
  inset: 0;
  background-image:
    linear-gradient(to right, rgba(99, 102, 241, 0.07) 1px, transparent 1px),
    linear-gradient(to bottom, rgba(99, 102, 241, 0.07) 1px, transparent 1px);
  background-size: 56px 56px;
  -webkit-mask-image: radial-gradient(circle at 50% 42%, rgba(0, 0, 0, 0.9) 0%, transparent 72%);
  mask-image: radial-gradient(circle at 50% 42%, rgba(0, 0, 0, 0.9) 0%, transparent 72%);
  pointer-events: none;
}

.login-tools {
  position: absolute;
  top: 22px;
  right: 22px;
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 4px 6px;
  border: 1px solid rgba(17, 24, 39, 0.05);
  border-radius: 999px;
  background: rgba(255, 255, 255, 0.66);
  backdrop-filter: blur(10px);
}

.login-lang {
  width: 112px;
}

.login-lang :deep(.ant-select-selector) {
  font-size: 12px;
}

.login-card {
  position: relative;
  width: 100%;
  max-width: 440px;
  padding: 44px 40px 38px;
  border: 1px solid rgba(17, 24, 39, 0.05);
  border-radius: 20px;
  background: rgba(255, 255, 255, 0.94);
  box-shadow:
    0 30px 70px -28px rgba(79, 70, 229, 0.35),
    0 10px 24px -16px rgba(16, 185, 129, 0.35);
  backdrop-filter: blur(10px);
}

.login-logo {
  display: block;
  box-sizing: content-box;
  width: 56px;
  height: 56px;
  margin: 0 auto 18px;
  padding: 10px;
  border-radius: 18px;
  background: linear-gradient(135deg, #eef2ff 0%, #ecfdf5 100%);
  box-shadow: inset 0 0 0 1px rgba(79, 70, 229, 0.08);
  filter: drop-shadow(0 8px 16px rgba(79, 70, 229, 0.18));
}

.login-title {
  margin: 0 0 26px;
  color: #111827;
  font-size: 28px;
  font-weight: 700;
  letter-spacing: 0.02em;
  text-align: center;
}

.login-form :deep(.ant-form-item) {
  margin-bottom: 20px;
}

.login-form :deep(.ant-form-item-label > label) {
  font-size: 14px;
  font-weight: 600;
}

.login-form :deep(.ant-form-item-required::before) {
  display: none !important;
}

.login-form :deep(.ant-input-affix-wrapper),
.login-form :deep(.ant-input) {
  border-radius: 10px;
}

.login-form :deep(.ant-input-affix-wrapper-lg),
.login-form :deep(.ant-input-lg) {
  min-height: 46px;
}

.login-form :deep(.ant-input-affix-wrapper .anticon) {
  color: #9ca3af;
  font-size: 16px;
}

.login-submit {
  height: 46px;
  margin-top: 6px;
  border-radius: 10px;
  font-size: 16px;
  font-weight: 600;
  box-shadow: 0 12px 24px -12px rgba(22, 119, 255, 0.8);
}

.login-page.is-dark {
  background:
    radial-gradient(720px 420px at 82% 8%, rgba(16, 185, 129, 0.16), transparent 65%),
    radial-gradient(760px 520px at 12% 90%, rgba(99, 102, 241, 0.18), transparent 68%),
    linear-gradient(135deg, #08090f 0%, #0b1211 55%, #0a0912 100%);
}

.is-dark .login-grid {
  background-image:
    linear-gradient(to right, rgba(148, 163, 184, 0.08) 1px, transparent 1px),
    linear-gradient(to bottom, rgba(148, 163, 184, 0.08) 1px, transparent 1px);
}

.is-dark .login-tools {
  border-color: rgba(255, 255, 255, 0.08);
  background: rgba(20, 21, 29, 0.6);
}

.is-dark .login-logo {
  background: rgba(255, 255, 255, 0.06);
  box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.08);
}

.is-dark .login-card {
  border-color: rgba(255, 255, 255, 0.07);
  background: rgba(20, 21, 29, 0.88);
  box-shadow: 0 30px 70px -28px rgba(0, 0, 0, 0.8);
}

.is-dark .login-title {
  color: #f8fafc;
}

@media (max-width: 420px) {
  .login-card {
    padding: 32px 22px 26px;
    border-radius: 16px;
  }

  .login-title {
    font-size: 24px;
  }

  .login-tools {
    top: 14px;
    right: 14px;
  }
}
</style>
