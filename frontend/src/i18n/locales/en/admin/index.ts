import overview from './overview'
import channels from './channels'
import accounts from './accounts'
import resources from './resources'
import ops from './ops'
import settings from './settings'
import audit from './audit'
import promptAudit from './promptAudit'
import plugins from './plugins'
import userRequestAudit from './userRequestAudit'
import pool from './pool'
import slotKernel from './slotKernel'
import riskAudit from './riskAudit'

export default {
  ...overview,
  ...channels,
  ...accounts,
  ...resources,
  ...ops,
  ...settings,
  ...audit,
  ...promptAudit,
  ...plugins,
  ...userRequestAudit,
  ...pool,
  ...slotKernel,
  ...riskAudit,
}
