package com.lovitus.mddagent;

import android.content.Context;

/** In-memory presentation only. Resource IDs never enter durable or wire state. */
public final class UiText {
    public static final UiText EMPTY = new UiText(0,null,new Object[0]);
    public final int resource;
    private final String literal;
    private final Object[] arguments;
    private UiText(int resource,String literal,Object[] arguments){this.resource=resource;this.literal=literal;this.arguments=arguments.clone();}
    public static UiText of(int resource,Object... arguments){return new UiText(resource,null,arguments);}
    public static UiText raw(String text){return text==null||text.isEmpty()?EMPTY:new UiText(0,text,new Object[0]);}
    public boolean empty(){return resource==0&&(literal==null||literal.isEmpty());}
    public String render(Context context){
        if(empty())return "";
        if(resource==0)return literal;
        Object[] values=arguments.clone();
        for(int i=0;i<values.length;i++)if(values[i] instanceof UiText)values[i]=((UiText)values[i]).render(context);
        return context.getString(resource,values);
    }
}
