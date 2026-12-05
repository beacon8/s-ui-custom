import { createApp } from 'vue'
import Antd from 'ant-design-vue'
import 'ant-design-vue/dist/reset.css'
import CustomerGroup from './CustomerGroup.vue'

const mount = document.getElementById('customer-app')
const bootElement = document.getElementById('customer-boot')
if (mount && bootElement) {
  let boot: unknown = null
  try {
    boot = JSON.parse(bootElement.textContent || 'null')
  } catch {
    boot = null
  }
  if (boot) {
    createApp(CustomerGroup, { boot }).use(Antd).mount(mount)
  }
}
