import { useState } from 'react';
import { Alert, Button, Form, Input } from '@arco-design/web-react';
import { IconLock, IconMoonFill, IconSunFill, IconUser } from '@arco-design/web-react/icon';
import * as api from './api';
import Logo from './components/Logo';

interface Props {
  onConnected: () => void;
  initialError?: string;
  dark: boolean;
  onToggleTheme: () => void;
}

/* Login.
 *
 * One card now: username + password. The server keeps the session and the
 * browser holds it as an HttpOnly cookie, so F5 (or reopening the tab) does
 * not log the operator out — that was the whole reason the old token
 * card existed and why it vanished on every reload.
 *
 * First start: turnout / turnout. The console shows a warning until the
 * 账号安全 page has been used to change it.
 */
export default function Login({ onConnected, initialError, dark, onToggleTheme }: Props) {
  const [form] = Form.useForm();
  const [err, setErr] = useState(initialError || '');
  const [busy, setBusy] = useState(false);

  const submit = async (values: { username: string; password: string }) => {
    setBusy(true);
    setErr('');
    try {
      await api.login(values.username || '', values.password || '');
      form.setFieldValue('password', ''); // do not leave it in the DOM
      onConnected();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="login">
      <Button
        className="login-theme"
        shape="circle"
        icon={dark ? <IconSunFill /> : <IconMoonFill />}
        onClick={onToggleTheme}
        aria-label="切换主题"
      />
      <div className="login-hero">
        <Logo size={56} />
        <h1>Turnout</h1>
        <p className="login-cn">道岔网关 · 控制台</p>
        <p className="login-tag">
          旁挂在办公网防火墙上，逐条流量判定走哪条道 —— 员工零配置、零客户端、零感知。
        </p>
        <ul className="login-points">
          <li>节点打分与站点探针，实时可见</li>
          <li>订阅增删改，一处完成</li>
          <li>按终端 IP 秒查出口</li>
        </ul>
      </div>

      <div className="login-card">
        <h2>登录控制台</h2>
        <p className="login-hint">
          首次部署的默认账号是 <code>turnout / turnout</code>，登录后请到「账号安全」修改。
          登录状态保存在服务端会话中，刷新页面不会退出。
        </p>
        <Form
          form={form}
          layout="vertical"
          onSubmit={submit}
          initialValues={{ username: 'turnout', password: '' }}
          autoComplete="on"
        >
          <Form.Item label="用户名" field="username" rules={[{ required: true, message: '必填' }]}>
            <Input prefix={<IconUser />} placeholder="turnout" autoComplete="username" spellCheck={false} />
          </Form.Item>
          <Form.Item label="密码" field="password" rules={[{ required: true, message: '必填' }]}>
            <Input.Password prefix={<IconLock />} placeholder="密码" autoComplete="current-password" />
          </Form.Item>
          {err && <Alert type="error" content={err} className="login-err" />}
          <Button type="primary" htmlType="submit" long loading={busy} size="large">
            登录
          </Button>
        </Form>
      </div>
    </div>
  );
}
